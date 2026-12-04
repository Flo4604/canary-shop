// Command gossip runs a small gossip cluster across the instances of one
// Unkey deployment. Each instance finds its peers by resolving
// UNKEY_PRIVATE_HOST, sends heartbeats and messages to a few of them over UDP
// every second, and passes on what it hears. A new message is also pushed at
// once, without waiting for the next round: to peers in the sender's region
// and to one random peer in each other region. Each instance forwards it
// within its own region as soon as it first hears it, so the message crosses
// between two regions once. A message said on one instance
// reaches every instance in every region, and an instance that stops sending
// heartbeats is marked suspect, then dead. POST /api/kill makes an instance
// go silent and exit, so the page shows that happen.
package main

import (
	"context"
	"crypto/rand"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	mrand "math/rand/v2"
	"net"
	"net/http"
	"os"
	"os/signal"
	"slices"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"
)

//go:embed index.html
var indexHTML []byte

const (
	gossipPort       = 7946
	intervalRound    = time.Second
	intervalResolve  = 5 * time.Second
	fanout           = 2
	packetSizeMax    = 1200
	membersPerPacket = 4
	rumorsMax        = 30
	rumorRounds      = 6
	textLengthMax    = 140
	suspectAfter     = 5 * time.Second
	deadAfter        = 15 * time.Second
	forgetAfter      = time.Minute
	// killExitAfter is longer than deadAfter, so the others mark a killed
	// instance dead before Kubernetes restarts it.
	killExitAfter = 20 * time.Second
)

type member struct {
	ID     string `json:"id"`
	Region string `json:"region"`
	Addr   string `json:"addr"`
	// Inc is when the process started, in Unix milliseconds. A restarted
	// instance keeps its ID and starts its heartbeat at 0 again, so a higher
	// Inc replaces the member whatever its heartbeat.
	Inc       int64  `json:"inc"`
	Heartbeat uint64 `json:"hb"`
}

type rumor struct {
	ID     string `json:"id"`
	Origin string `json:"origin"`
	Region string `json:"region"`
	Text   string `json:"text"`
	At     int64  `json:"at"`
	Hops   int    `json:"hops"`
}

// packet is one UDP datagram. It stays under packetSizeMax, so it is never
// fragmented on its way to another region.
type packet struct {
	From    string   `json:"from"`
	Members []member `json:"m"`
	Rumors  []rumor  `json:"r"`
}

type known struct {
	member
	// seen is when this instance last saw the member's heartbeat go up.
	seen time.Time
}

type held struct {
	rumor
	from     string
	received time.Time
	// rounds is how many more packets carry this rumor first.
	rounds int
}

type node struct {
	host string
	conn *net.UDPConn

	mu       sync.Mutex
	self     member
	ownIPs   []string
	peers    map[string]struct{}
	members  map[string]*known
	rumors   map[string]*held
	lastSay  time.Time
	killedAt time.Time
	sent     uint64
	received uint64
	dropped  uint64
}

func main() {
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stderr, nil)))
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}

	conn, err := net.ListenUDP("udp4", &net.UDPAddr{Port: gossipPort})
	if err != nil {
		slog.Error("gossip listen", "error", err)
		os.Exit(1)
	}

	n := newNode(conn)
	go n.listen()
	go n.loop(ctx)

	srv := &http.Server{Addr: ":" + port, Handler: handler(n, port), ReadHeaderTimeout: 5 * time.Second, WriteTimeout: 30 * time.Second}
	done := make(chan error, 1)
	go func() { done <- srv.ListenAndServe() }()

	select {
	case err := <-done:
		slog.Error("gossip stopped", "error", err)
		os.Exit(1)
	case <-ctx.Done():
		shutdown, stop := context.WithTimeout(context.Background(), 20*time.Second)
		defer stop()
		if err := srv.Shutdown(shutdown); err != nil && !errors.Is(err, http.ErrServerClosed) {
			slog.Error("gossip shutdown", "error", err)
		}
		conn.Close()
	}
}

func newNode(conn *net.UDPConn) *node {
	id := os.Getenv("UNKEY_INSTANCE_ID")
	if id == "" {
		id, _ = os.Hostname()
	}
	var ips []string
	addrs, _ := net.InterfaceAddrs()
	for _, a := range addrs {
		if ipnet, ok := a.(*net.IPNet); ok && !ipnet.IP.IsLoopback() && ipnet.IP.To4() != nil {
			ips = append(ips, ipnet.IP.String())
		}
	}
	self := member{ID: id, Region: os.Getenv("UNKEY_REGION"), Inc: time.Now().UnixMilli()}
	if len(ips) > 0 {
		self.Addr = ips[0]
	}
	return &node{
		host:    os.Getenv("UNKEY_PRIVATE_HOST"),
		conn:    conn,
		self:    self,
		ownIPs:  ips,
		peers:   map[string]struct{}{},
		members: map[string]*known{},
		rumors:  map[string]*held{},
	}
}

func (n *node) loop(ctx context.Context) {
	n.resolve(ctx)
	round := time.NewTicker(intervalRound)
	defer round.Stop()
	resolve := time.NewTicker(intervalResolve)
	defer resolve.Stop()
	chatter := time.NewTimer(chatterDelay())
	defer chatter.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-round.C:
			n.round()
		case <-resolve.C:
			n.resolve(ctx)
		case <-chatter.C:
			n.chatter()
			chatter.Reset(chatterDelay())
		}
	}
}

// resolve replaces the peers with the other addresses of UNKEY_PRIVATE_HOST.
// DNS lists only ready instances of this deployment, in every region. On an
// error the old peers stay.
func (n *node) resolve(ctx context.Context) {
	if n.host == "" {
		return
	}
	lookup, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	addrs, err := net.DefaultResolver.LookupHost(lookup, n.host+".")
	if err != nil {
		slog.Warn("resolve peers", "error", err)
		return
	}
	peers := map[string]struct{}{}
	for _, a := range addrs {
		if !slices.Contains(n.ownIPs, a) {
			peers[a] = struct{}{}
		}
	}
	n.mu.Lock()
	n.peers = peers
	n.mu.Unlock()
}

// round raises this instance's heartbeat and sends one packet to fanout
// random peers.
func (n *node) round() {
	n.mu.Lock()
	if !n.killedAt.IsZero() {
		n.mu.Unlock()
		return
	}
	n.self.Heartbeat++
	now := time.Now()
	for id, k := range n.members {
		if now.Sub(k.seen) > forgetAfter {
			delete(n.members, id)
		}
	}
	body := n.packetLocked(now)
	peers := n.pickLocked("")
	n.mu.Unlock()

	n.send(body, peers)
}

// pickLocked returns up to fanout random peers other than exclude.
func (n *node) pickLocked(exclude string) []string {
	peers := make([]string, 0, len(n.peers))
	for ip := range n.peers {
		if ip != exclude {
			peers = append(peers, ip)
		}
	}
	mrand.Shuffle(len(peers), func(i, j int) { peers[i], peers[j] = peers[j], peers[i] })
	return peers[:min(fanout, len(peers))]
}

// pushTargetsLocked groups the peers by the region their members report. A
// peer with no member yet, as just after a start, counts as local, so a push
// still goes somewhere before regions are known.
func (n *node) pushTargetsLocked(exclude string, crossRegion bool) []string {
	regions := map[string]string{}
	for _, k := range n.members {
		regions[k.Addr] = k.Region
	}
	var local []string
	remote := map[string][]string{}
	for ip := range n.peers {
		if ip == exclude {
			continue
		}
		region, ok := regions[ip]
		if !ok || region == n.self.Region {
			local = append(local, ip)
			continue
		}
		remote[region] = append(remote[region], ip)
	}
	mrand.Shuffle(len(local), func(i, j int) { local[i], local[j] = local[j], local[i] })
	targets := local[:min(fanout, len(local))]
	if crossRegion {
		for _, ips := range remote {
			targets = append(targets, ips[mrand.IntN(len(ips))])
		}
	}
	return targets
}

func (n *node) send(body []byte, peers []string) {
	for _, ip := range peers {
		if _, err := n.conn.WriteToUDP(body, &net.UDPAddr{IP: net.ParseIP(ip), Port: gossipPort}); err != nil {
			slog.Warn("send gossip", "peer", ip, "error", err)
			continue
		}
		n.mu.Lock()
		n.sent++
		n.mu.Unlock()
	}
}

// push sends rumors this instance has just said or first heard, without
// waiting for the next round, to fanout peers in its own region other than
// exclude. With crossRegion, it also sends them to one random peer in each
// other region, which forwards them within that region.
func (n *node) push(rumors []rumor, exclude string, crossRegion bool) {
	if len(rumors) == 0 || n.conn == nil {
		return
	}
	n.mu.Lock()
	p := packet{From: n.self.ID, Members: []member{n.self}, Rumors: rumors}
	peers := n.pushTargetsLocked(exclude, crossRegion)
	n.mu.Unlock()
	body, err := json.Marshal(p)
	if err != nil || len(body) > packetSizeMax {
		return
	}
	n.send(body, peers)
}

// packetLocked fills a packet with this instance and up to membersPerPacket
// random members heard from recently, then the rumors still being spread,
// then older rumors in random order, as many as fit. Members spread over a
// few rounds this way and leave room for rumors. The older rumors reach
// instances that started after a rumor was said.
func (n *node) packetLocked(now time.Time) []byte {
	p := packet{From: n.self.ID, Members: []member{n.self}, Rumors: []rumor{}}
	var recent []member
	for _, k := range n.members {
		if now.Sub(k.seen) < deadAfter {
			recent = append(recent, k.member)
		}
	}
	mrand.Shuffle(len(recent), func(i, j int) { recent[i], recent[j] = recent[j], recent[i] })
	p.Members = append(p.Members, recent[:min(membersPerPacket, len(recent))]...)
	var hot, cold []*held
	for _, h := range n.rumors {
		if h.rounds > 0 {
			hot = append(hot, h)
		} else {
			cold = append(cold, h)
		}
	}
	sort.Slice(hot, func(i, j int) bool { return hot[i].rounds > hot[j].rounds })
	mrand.Shuffle(len(cold), func(i, j int) { cold[i], cold[j] = cold[j], cold[i] })

	body, _ := json.Marshal(p)
	for _, h := range append(hot, cold...) {
		p.Rumors = append(p.Rumors, h.rumor)
		next, err := json.Marshal(p)
		if err != nil || len(next) > packetSizeMax {
			p.Rumors = p.Rumors[:len(p.Rumors)-1]
			continue
		}
		body = next
		if h.rounds > 0 {
			h.rounds--
		}
	}
	return body
}

func (n *node) listen() {
	buf := make([]byte, 64*1024)
	for {
		size, from, err := n.conn.ReadFromUDP(buf)
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			continue
		}
		n.receive(from.IP.String(), buf[:size])
	}
}

// receive merges a packet. Only addresses in the current DNS answer are
// accepted, so nothing outside this deployment can join the cluster.
func (n *node) receive(ip string, data []byte) {
	n.push(n.merge(ip, data), ip, false)
}

// merge adds a packet's members and rumors and returns the rumors it had not
// heard before.
func (n *node) merge(ip string, data []byte) []rumor {
	var p packet
	n.mu.Lock()
	defer n.mu.Unlock()
	if !n.killedAt.IsZero() {
		return nil
	}
	if _, ok := n.peers[ip]; !ok || json.Unmarshal(data, &p) != nil {
		n.dropped++
		return nil
	}
	n.received++
	now := time.Now()
	for _, m := range p.Members {
		if m.ID == "" || m.ID == n.self.ID || len(m.ID) > 64 || len(m.Region) > 32 || len(m.Addr) > 45 {
			continue
		}
		k, ok := n.members[m.ID]
		if !ok {
			n.members[m.ID] = &known{member: m, seen: now}
			continue
		}
		if m.Inc > k.Inc || (m.Inc == k.Inc && m.Heartbeat > k.Heartbeat) {
			k.member = m
			k.seen = now
		}
	}
	var fresh []rumor
	for _, r := range p.Rumors {
		if _, ok := n.rumors[r.ID]; ok || !validRumor(r) {
			continue
		}
		r.Hops++
		n.rumors[r.ID] = &held{rumor: r, from: p.From, received: now, rounds: rumorRounds}
		fresh = append(fresh, r)
	}
	n.trimLocked()
	return fresh
}

func validRumor(r rumor) bool {
	return r.ID != "" && len(r.ID) <= 32 && len(r.Origin) <= 64 && len(r.Region) <= 32 &&
		utf8.ValidString(r.Text) && utf8.RuneCountInString(r.Text) <= textLengthMax
}

// trimLocked keeps the rumorsMax newest rumors.
func (n *node) trimLocked() {
	for len(n.rumors) > rumorsMax {
		oldest := ""
		for id, h := range n.rumors {
			if oldest == "" || h.At < n.rumors[oldest].At {
				oldest = id
			}
		}
		delete(n.rumors, oldest)
	}
}

var errTooFast = errors.New("one message per second per instance")

func (n *node) say(text string) (rumor, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return rumor{}, errors.New("empty message")
	}
	if runes := []rune(text); len(runes) > textLengthMax {
		text = string(runes[:textLengthMax])
	}
	id := make([]byte, 8)
	rand.Read(id)

	n.mu.Lock()
	now := time.Now()
	if now.Sub(n.lastSay) < time.Second {
		n.mu.Unlock()
		return rumor{}, errTooFast
	}
	n.lastSay = now
	r := rumor{ID: hex.EncodeToString(id), Origin: n.self.ID, Region: n.self.Region, Text: text, At: now.UnixMilli()}
	n.rumors[r.ID] = &held{rumor: r, received: now, rounds: rumorRounds}
	n.trimLocked()
	n.mu.Unlock()

	n.push([]rumor{r}, "", true)
	return r, nil
}

var lines = []string{
	"hello from %s",
	"%s checking in",
	"anyone else awake? (%s)",
	"the weather in %s is fine, thanks",
	"%s: still here",
	"ping from %s",
}

var errKilled = errors.New("this instance is already killed")

// kill stops this instance's gossip and fails its health check at once, and
// exits the process after killExitAfter. Kubernetes then restarts it.
func (n *node) kill() error {
	n.mu.Lock()
	defer n.mu.Unlock()
	if !n.killedAt.IsZero() {
		return errKilled
	}
	n.killedAt = time.Now()
	slog.Warn("killed by request, exiting soon", "after", killExitAfter.String())
	go func() {
		time.Sleep(killExitAfter)
		os.Exit(1)
	}()
	return nil
}

func (n *node) killed() bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	return !n.killedAt.IsZero()
}

// chatter says a random line, so the cluster has traffic without a visitor.
func (n *node) chatter() {
	if n.killed() {
		return
	}
	region := n.self.Region
	if region == "" {
		region = "somewhere"
	}
	if _, err := n.say(fmt.Sprintf(lines[mrand.IntN(len(lines))], region)); err != nil {
		slog.Warn("chatter", "error", err)
	}
}

func chatterDelay() time.Duration {
	return 45*time.Second + mrand.N(30*time.Second)
}

type memberView struct {
	member
	HeardMs int64  `json:"heardMs"`
	Status  string `json:"status"`
}

type rumorView struct {
	rumor
	From      string `json:"from,omitempty"`
	LatencyMs int64  `json:"latencyMs"`
}

type nodeView struct {
	Self     member       `json:"self"`
	Members  []memberView `json:"members"`
	Rumors   []rumorView  `json:"rumors"`
	Peers    []string     `json:"peers"`
	Sent     uint64       `json:"sent"`
	Received uint64       `json:"received"`
	Dropped  uint64       `json:"dropped"`
	KilledAt int64        `json:"killedAt,omitempty"`
}

func (n *node) view() nodeView {
	n.mu.Lock()
	defer n.mu.Unlock()
	now := time.Now()
	v := nodeView{Self: n.self, Members: []memberView{}, Rumors: []rumorView{}, Peers: []string{}, Sent: n.sent, Received: n.received, Dropped: n.dropped}
	for _, k := range n.members {
		age := now.Sub(k.seen)
		status := "alive"
		switch {
		case age >= deadAfter:
			status = "dead"
		case age >= suspectAfter:
			status = "suspect"
		}
		v.Members = append(v.Members, memberView{member: k.member, HeardMs: age.Milliseconds(), Status: status})
	}
	sort.Slice(v.Members, func(i, j int) bool {
		a, b := v.Members[i], v.Members[j]
		return a.Region < b.Region || (a.Region == b.Region && a.ID < b.ID)
	})
	for _, h := range n.rumors {
		rv := rumorView{rumor: h.rumor, From: h.from}
		if h.from != "" {
			rv.LatencyMs = h.received.UnixMilli() - h.At
		}
		v.Rumors = append(v.Rumors, rv)
	}
	sort.Slice(v.Rumors, func(i, j int) bool { return v.Rumors[i].At > v.Rumors[j].At })
	for ip := range n.peers {
		v.Peers = append(v.Peers, ip)
	}
	sort.Strings(v.Peers)
	if !n.killedAt.IsZero() {
		v.KilledAt = n.killedAt.UnixMilli()
	}
	return v
}

type nodeResult struct {
	IP     string    `json:"ip"`
	Millis int64     `json:"ms"`
	Err    string    `json:"err,omitempty"`
	Node   *nodeView `json:"node,omitempty"`
}

var client = &http.Client{Timeout: 3 * time.Second}

// cluster asks every instance in the DNS answer for its view, over HTTP on
// the private network, so the page can show which instance holds which
// message.
func (n *node) cluster(ctx context.Context, port string) ([]nodeResult, error) {
	if n.host == "" {
		return []nodeResult{}, nil
	}
	lookup, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	addrs, err := net.DefaultResolver.LookupHost(lookup, n.host+".")
	if err != nil {
		return nil, err
	}
	sort.Strings(addrs)
	out := make([]nodeResult, len(addrs))
	var wg sync.WaitGroup
	for i, ip := range addrs {
		wg.Go(func() { out[i] = fetchNode(ctx, ip, port) })
	}
	wg.Wait()
	return out, nil
}

func fetchNode(ctx context.Context, ip, port string) nodeResult {
	res := nodeResult{IP: ip}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+net.JoinHostPort(ip, port)+"/api/node", nil)
	if err != nil {
		res.Err = err.Error()
		return res
	}
	start := time.Now()
	resp, err := client.Do(req)
	res.Millis = time.Since(start).Milliseconds()
	if err != nil {
		res.Err = err.Error()
		return res
	}
	defer resp.Body.Close()
	var v nodeView
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&v); err != nil {
		res.Err = err.Error()
		return res
	}
	res.Node = &v
	return res
}

func handler(n *node, port string) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		w.Write(indexHTML)
	})
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		if n.killed() {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "killed"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	// kill kills the instance at ip, which must be this instance or in its
	// current DNS answer. Another instance is asked over the private network.
	mux.HandleFunc("POST /api/kill", func(w http.ResponseWriter, r *http.Request) {
		ip := r.URL.Query().Get("ip")
		if ip == "" || slices.Contains(n.ownIPs, ip) {
			if err := n.kill(); err != nil {
				writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
				return
			}
			writeJSON(w, http.StatusOK, map[string]string{"killed": n.self.ID})
			return
		}
		n.mu.Lock()
		_, ok := n.peers[ip]
		n.mu.Unlock()
		if !ok {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "ip is not in the current DNS answer"})
			return
		}
		req, err := http.NewRequestWithContext(r.Context(), http.MethodPost, "http://"+net.JoinHostPort(ip, port)+"/api/kill", nil)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		resp, err := client.Do(req)
		if err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
			return
		}
		defer resp.Body.Close()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(resp.StatusCode)
		io.Copy(w, io.LimitReader(resp.Body, 4096))
	})
	mux.HandleFunc("GET /api/node", func(w http.ResponseWriter, r *http.Request) { writeJSON(w, http.StatusOK, n.view()) })
	mux.HandleFunc("GET /api/cluster", func(w http.ResponseWriter, r *http.Request) {
		nodes, err := n.cluster(r.Context(), port)
		if err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]string{"error": "dns: " + err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"self": n.view(), "host": n.host, "nodes": nodes})
	})
	mux.HandleFunc("POST /api/say", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Text string `json:"text"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&body); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON"})
			return
		}
		rm, err := n.say(body.Text)
		switch {
		case errors.Is(err, errTooFast):
			writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": err.Error()})
		case err != nil:
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		default:
			writeJSON(w, http.StatusOK, rm)
		}
	})
	return mux
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		slog.Warn("write response", "error", err)
	}
}
