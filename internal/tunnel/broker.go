// Package tunnel is a minimal reverse tunnel carried over plain HTTP, so a
// process on a developer's machine can serve requests the proxy routes to it.
//
// The Broker runs inside the proxy (on a loopback port). Traefik routes
// APIPrefix to it for the tunnel client, and routes matched experiment traffic
// to it as an ordinary upstream:
//
//	GET  APIPrefix/poll?tunnel=<t>  client long-polls for the next request (204 = none yet)
//	POST APIPrefix/respond/<id>     client delivers that request's response
//
// Both calls need "Authorization: Bearer <secret>". Any other path is a request
// to forward: it is queued for a client polling the same tunnel and the broker
// waits for the response.
//
// Several tunnels can be open at once, one per client machine. A forwarded
// request names its tunnel in the TunnelHeader header, which the route that
// sends it here sets (so a caller cannot choose another's); a client names the
// tunnel it serves in the "tunnel" query parameter of its poll. Requests for a
// tunnel go only to its own clients. Bodies are buffered (no streaming or websockets), and the queue is
// in memory, so this suits one dyno.
package tunnel

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

// APIPrefix is the path the tunnel client talks to.
const APIPrefix = "/.dyno-proxy/tunnel"

// TunnelHeader names the tunnel a forwarded request is for. It is removed
// before the request is handed to the client.
const TunnelHeader = "X-Dyno-Proxy-Tunnel"

const (
	maxBody        = 10 << 20
	pollTimeout    = 25 * time.Second // under Heroku's 55s idle limit
	requestTimeout = 30 * time.Second
	clientTTL      = 2 * pollTimeout // a client is "connected" if it polled this recently
)

// Request is a proxied request handed to the client.
type Request struct {
	ID      string              `json:"id"`
	Method  string              `json:"method"`
	URI     string              `json:"uri"` // path and query
	Headers map[string][]string `json:"headers"`
	Body    string              `json:"body"` // base64
}

// Response is the client's answer to a Request.
type Response struct {
	Status  int                 `json:"status"`
	Headers map[string][]string `json:"headers"`
	Body    string              `json:"body"` // base64
}

// tunnel is the queue of one client machine's requests.
type tunnel struct {
	queue    chan Request
	lastPoll time.Time // guarded by Broker.mu
}

// Broker is the http.Handler described in the package comment.
type Broker struct {
	secret string

	mu      sync.Mutex
	tunnels map[string]*tunnel
	pending map[string]chan Response
}

// NewBroker returns a Broker that accepts client calls bearing secret.
func NewBroker(secret string) *Broker {
	return &Broker{
		secret:  secret,
		tunnels: map[string]*tunnel{},
		pending: map[string]chan Response{},
	}
}

// tunnel returns the named tunnel, creating it on first use. b.mu must be held.
func (b *Broker) tunnel(name string) *tunnel {
	t, ok := b.tunnels[name]
	if !ok {
		t = &tunnel{queue: make(chan Request, 64)}
		b.tunnels[name] = t
	}
	return t
}

func (b *Broker) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.URL.Path == APIPrefix+"/poll":
		b.poll(w, r)
	case strings.HasPrefix(r.URL.Path, APIPrefix+"/respond/"):
		b.respond(w, r, strings.TrimPrefix(r.URL.Path, APIPrefix+"/respond/"))
	case strings.HasPrefix(r.URL.Path, APIPrefix):
		http.NotFound(w, r)
	default:
		b.forward(w, r)
	}
}

func (b *Broker) authorized(r *http.Request) bool {
	got := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	return b.secret != "" && subtle.ConstantTimeCompare([]byte(got), []byte(b.secret)) == 1
}

func (b *Broker) connected(name string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	t, ok := b.tunnels[name]
	return ok && time.Since(t.lastPoll) < clientTTL
}

func (b *Broker) poll(w http.ResponseWriter, r *http.Request) {
	if !b.authorized(r) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	b.mu.Lock()
	t := b.tunnel(r.URL.Query().Get("tunnel"))
	t.lastPoll = time.Now()
	b.mu.Unlock()

	select {
	case req := <-t.queue:
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(req)
	case <-time.After(pollTimeout):
		w.WriteHeader(http.StatusNoContent)
	case <-r.Context().Done():
	}
}

func (b *Broker) respond(w http.ResponseWriter, r *http.Request, id string) {
	if !b.authorized(r) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	var resp Response
	if err := json.NewDecoder(io.LimitReader(r.Body, 2*maxBody)).Decode(&resp); err != nil {
		http.Error(w, "bad response", http.StatusBadRequest)
		return
	}
	b.mu.Lock()
	ch, ok := b.pending[id]
	delete(b.pending, id)
	b.mu.Unlock()
	if !ok {
		http.Error(w, "unknown or expired request", http.StatusGone)
		return
	}
	ch <- resp // buffered
	w.WriteHeader(http.StatusNoContent)
}

// forward queues a request for the client and relays its response.
func (b *Broker) forward(w http.ResponseWriter, r *http.Request) {
	name := r.Header.Get(TunnelHeader)
	if !b.connected(name) {
		http.Error(w, "no local tunnel is connected", http.StatusBadGateway)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if err != nil {
		http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
		return
	}

	idBytes := make([]byte, 12)
	rand.Read(idBytes)
	id := hex.EncodeToString(idBytes)
	ch := make(chan Response, 1)
	b.mu.Lock()
	b.pending[id] = ch
	b.mu.Unlock()
	forget := func() {
		b.mu.Lock()
		delete(b.pending, id)
		b.mu.Unlock()
	}

	headers := r.Header.Clone()
	headers.Del(TunnelHeader)
	req := Request{
		ID:      id,
		Method:  r.Method,
		URI:     r.URL.RequestURI(),
		Headers: headers,
		Body:    base64.StdEncoding.EncodeToString(body),
	}
	b.mu.Lock()
	queue := b.tunnel(name).queue
	b.mu.Unlock()
	select {
	case queue <- req:
	default:
		forget()
		http.Error(w, "tunnel is busy", http.StatusServiceUnavailable)
		return
	}

	select {
	case resp := <-ch:
		payload, err := base64.StdEncoding.DecodeString(resp.Body)
		if err != nil || resp.Status < 100 || resp.Status > 599 {
			http.Error(w, "invalid response from tunnel", http.StatusBadGateway)
			return
		}
		for k, vs := range resp.Headers {
			switch strings.ToLower(k) {
			case "connection", "transfer-encoding", "content-length", "keep-alive", "upgrade":
				continue
			}
			for _, v := range vs {
				w.Header().Add(k, v)
			}
		}
		w.WriteHeader(resp.Status)
		w.Write(payload)
	case <-time.After(requestTimeout):
		forget()
		http.Error(w, "local tunnel timed out", http.StatusGatewayTimeout)
	case <-r.Context().Done():
		forget()
	}
}
