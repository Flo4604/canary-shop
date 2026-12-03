// Command netdemo shows Unkey private networking from inside a deployment.
// It lists the private hostnames Unkey injects, resolves each one, and calls
// a random resolved address, so a browser shows which replica and region
// answered. It also calls every other instance of its own deployment
// directly, to show that instances reach each other.
package main

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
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
)

//go:embed index.html
var indexHTML []byte

const selfVar = "UNKEY_PRIVATE_HOST"

type whoami struct {
	Instance   string   `json:"instance"`
	Region     string   `json:"region"`
	Deployment string   `json:"deployment"`
	IPs        []string `json:"ips"`
}

type target struct {
	Var  string `json:"var"`
	Host string `json:"host"`
	Path string `json:"path"`
}

type call struct {
	IP        string `json:"ip"`
	Status    int    `json:"status,omitempty"`
	Body      string `json:"body,omitempty"`
	Responder string `json:"responder"`
	Region    string `json:"region,omitempty"`
	Err       string `json:"err,omitempty"`
	Millis    int64  `json:"ms"`
}

type probe struct {
	target
	Addrs     []string `json:"addrs"`
	DNSErr    string   `json:"dnsErr,omitempty"`
	DNSMillis int64    `json:"dnsMs"`
	Call      *call    `json:"call,omitempty"`
}

// peer is one address of UNKEY_PRIVATE_HOST and the result of calling its
// /whoami directly.
type peer struct {
	call
	Self bool `json:"self"`
}

type peers struct {
	Host   string `json:"host"`
	DNSErr string `json:"dnsErr,omitempty"`
	Peers  []peer `json:"peers"`
}

func main() {
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stderr, nil)))
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}

	srv := &http.Server{Addr: ":" + port, Handler: handler(port), ReadHeaderTimeout: 5 * time.Second, WriteTimeout: 60 * time.Second}
	done := make(chan error, 1)
	go func() { done <- srv.ListenAndServe() }()

	select {
	case err := <-done:
		slog.Error("netdemo stopped", "error", err)
		os.Exit(1)
	case <-ctx.Done():
		shutdown, stop := context.WithTimeout(context.Background(), 20*time.Second)
		defer stop()
		if err := srv.Shutdown(shutdown); err != nil && !errors.Is(err, http.ErrServerClosed) {
			slog.Error("netdemo shutdown", "error", err)
		}
	}
}

func handler(port string) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		w.Write(indexHTML)
	})
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { writeJSON(w, map[string]string{"status": "ok"}) })
	mux.HandleFunc("GET /whoami", func(w http.ResponseWriter, r *http.Request) { writeJSON(w, self()) })
	mux.HandleFunc("GET /api/state", func(w http.ResponseWriter, r *http.Request) {
		targets := targets()
		probes := make([]probe, len(targets))
		for i, t := range targets {
			probes[i] = probeOnce(r.Context(), t, port)
		}
		writeJSON(w, map[string]any{"self": self(), "probes": probes, "peers": callPeers(r.Context(), port)})
	})
	// spray resolves and calls one target n times, so the page can show how
	// calls spread over replicas and regions.
	mux.HandleFunc("GET /api/spray", func(w http.ResponseWriter, r *http.Request) {
		name := r.URL.Query().Get("var")
		t := findTarget(name)
		if t == nil {
			http.Error(w, "unknown variable", http.StatusNotFound)
			return
		}
		calls := make([]call, 0, 20)
		for range 20 {
			p := probeOnce(r.Context(), *t, port)
			if p.Call != nil {
				calls = append(calls, *p.Call)
			} else {
				calls = append(calls, call{Err: "dns: " + p.DNSErr})
			}
		}
		writeJSON(w, map[string]any{"var": name, "calls": calls})
	})
	// call calls one address of a target. The address must be in the
	// target's DNS answer at request time, so the endpoint cannot reach any
	// other IP.
	mux.HandleFunc("GET /api/call", func(w http.ResponseWriter, r *http.Request) {
		t := findTarget(r.URL.Query().Get("var"))
		if t == nil {
			http.Error(w, "unknown variable", http.StatusNotFound)
			return
		}
		ip := r.URL.Query().Get("ip")
		ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
		defer cancel()
		addrs, err := net.DefaultResolver.LookupHost(ctx, t.Host+".")
		if err != nil {
			http.Error(w, "dns: "+err.Error(), http.StatusBadGateway)
			return
		}
		if !slices.Contains(addrs, ip) {
			http.Error(w, "ip is not in the current DNS answer of "+t.Var, http.StatusBadRequest)
			return
		}
		writeJSON(w, callIP(r.Context(), ip, port, *t))
	})
	return mux
}

func findTarget(name string) *target {
	for _, candidate := range targets() {
		if candidate.Var == name {
			return &candidate
		}
	}
	return nil
}

func self() whoami {
	instance, _ := os.Hostname()
	var ips []string
	addrs, _ := net.InterfaceAddrs()
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok && !n.IP.IsLoopback() && n.IP.To4() != nil {
			ips = append(ips, n.IP.String())
		}
	}
	return whoami{Instance: instance, Region: os.Getenv("UNKEY_REGION"), Deployment: os.Getenv("UNKEY_DEPLOYMENT_ID"), IPs: ips}
}

// targets returns UNKEY_PRIVATE_HOST and every connection variable. A
// connection named foo can set FOO_PATH to choose the path the demo calls on
// it; the default is /.
func targets() []target {
	var out []target
	for _, entry := range os.Environ() {
		key, value, _ := strings.Cut(entry, "=")
		if value == "" || !strings.HasSuffix(key, "_HOST") || strings.HasPrefix(key, "KUBERNETES_") {
			continue
		}
		if !strings.HasSuffix(value, ".unkey.internal") {
			continue
		}
		path := "/whoami"
		if key != selfVar {
			path = os.Getenv(strings.TrimSuffix(key, "_HOST") + "_PATH")
			if path == "" {
				path = "/"
			}
		}
		out = append(out, target{Var: key, Host: value, Path: path})
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].Var == selfVar || (out[j].Var != selfVar && out[i].Var < out[j].Var)
	})
	return out
}

func probeOnce(ctx context.Context, t target, port string) probe {
	p := probe{target: t}
	dnsCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	start := time.Now()
	addrs, err := net.DefaultResolver.LookupHost(dnsCtx, t.Host+".")
	p.DNSMillis = time.Since(start).Milliseconds()
	if err != nil {
		p.DNSErr = err.Error()
		return p
	}
	sort.Strings(addrs)
	p.Addrs = addrs

	ip := addrs[rand.IntN(len(addrs))]
	p.Call = callIP(ctx, ip, port, t)
	return p
}

// callPeers resolves UNKEY_PRIVATE_HOST and calls /whoami on every address
// at once. The address of this instance is marked, so the page can count only
// the other instances.
func callPeers(ctx context.Context, port string) *peers {
	t := findTarget(selfVar)
	if t == nil {
		return nil
	}
	out := &peers{Host: t.Host, Peers: []peer{}}
	dnsCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	addrs, err := net.DefaultResolver.LookupHost(dnsCtx, t.Host+".")
	if err != nil {
		out.DNSErr = err.Error()
		return out
	}
	sort.Strings(addrs)
	own := self().IPs
	out.Peers = make([]peer, len(addrs))
	var wg sync.WaitGroup
	for i, ip := range addrs {
		wg.Go(func() {
			out.Peers[i] = peer{call: *callIP(ctx, ip, port, *t), Self: slices.Contains(own, ip)}
		})
	}
	wg.Wait()
	return out
}

var client = &http.Client{
	Timeout: 4 * time.Second,
	// A fresh connection per call, so every call goes to the address it picked.
	Transport: &http.Transport{DisableKeepAlives: true},
}

func callIP(ctx context.Context, ip, port string, t target) *call {
	c := &call{IP: ip, Responder: ip}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+net.JoinHostPort(ip, port)+t.Path, nil)
	if err != nil {
		c.Err = err.Error()
		return c
	}
	req.Host = t.Host
	start := time.Now()
	resp, err := client.Do(req)
	c.Millis = time.Since(start).Milliseconds()
	if err != nil {
		c.Err = err.Error()
		return c
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
	c.Status = resp.StatusCode
	c.Body = strings.TrimSpace(string(body))

	var who whoami
	if json.Unmarshal(body, &who) == nil && who.Instance != "" {
		c.Responder = who.Instance
		c.Region = who.Region
	}
	return c
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	if err := json.NewEncoder(w).Encode(v); err != nil {
		slog.Warn("write response", "error", fmt.Sprint(err))
	}
}
