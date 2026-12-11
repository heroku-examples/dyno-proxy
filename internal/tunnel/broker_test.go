package tunnel

import (
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestForwardRoundTrip(t *testing.T) {
	broker := NewBroker("s3cret")
	broker.tunnel("").lastPoll = time.Now() // a client is about to poll
	srv := httptest.NewServer(broker)
	defer srv.Close()

	// A client serving one request.
	done := make(chan Request, 1)
	go func() {
		req, _ := http.NewRequest("GET", srv.URL+APIPrefix+"/poll", nil)
		req.Header.Set("Authorization", "Bearer s3cret")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Error(err)
			return
		}
		var got Request
		json.NewDecoder(resp.Body).Decode(&got)
		resp.Body.Close()
		done <- got

		out, _ := json.Marshal(Response{Status: 201, Headers: map[string][]string{"X-Local": {"yes"}}, Body: base64.StdEncoding.EncodeToString([]byte("hello"))})
		r2, _ := http.NewRequest("POST", srv.URL+APIPrefix+"/respond/"+got.ID, strings.NewReader(string(out)))
		r2.Header.Set("Authorization", "Bearer s3cret")
		http.DefaultClient.Do(r2)
	}()

	resp, err := http.Post(srv.URL+"/a/b?x=1", "text/plain", strings.NewReader("body"))
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 201 || string(b) != "hello" || resp.Header.Get("X-Local") != "yes" {
		t.Fatalf("got %d %q %v", resp.StatusCode, b, resp.Header)
	}
	got := <-done
	if got.Method != "POST" || got.URI != "/a/b?x=1" {
		t.Fatalf("client saw %+v", got)
	}
}

func TestNoClient(t *testing.T) {
	rec := httptest.NewRecorder()
	NewBroker("s").ServeHTTP(rec, httptest.NewRequest("GET", "/x", nil))
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("got %d", rec.Code)
	}
}

func TestAuth(t *testing.T) {
	b := NewBroker("s")
	for _, secret := range []string{"", "nope"} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest("GET", APIPrefix+"/poll", nil)
		if secret != "" {
			req.Header.Set("Authorization", "Bearer "+secret)
		}
		b.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("secret %q: got %d", secret, rec.Code)
		}
	}
	if rec := httptest.NewRecorder(); func() int {
		b.ServeHTTP(rec, httptest.NewRequest("POST", APIPrefix+"/respond/x", nil))
		return rec.Code
	}() != http.StatusUnauthorized {
		t.Fatal("respond must require auth")
	}
}

func TestEmptySecretNeverAuthorizes(t *testing.T) {
	rec := httptest.NewRecorder()
	NewBroker("").ServeHTTP(rec, httptest.NewRequest("GET", APIPrefix+"/poll", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("got %d", rec.Code)
	}
}

// Each tunnel only receives requests addressed to it.
func TestTunnelsAreIsolated(t *testing.T) {
	b := NewBroker("s")
	for _, name := range []string{"alice", "bob"} {
		b.tunnel(name).lastPoll = time.Now()
	}
	srv := httptest.NewServer(b)
	defer srv.Close()

	got := make(chan string, 2)
	for _, name := range []string{"alice", "bob"} {
		go func(name string) {
			req, _ := http.NewRequest("GET", srv.URL+APIPrefix+"/poll?tunnel="+name, nil)
			req.Header.Set("Authorization", "Bearer s")
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				return
			}
			var r Request
			json.NewDecoder(resp.Body).Decode(&r)
			resp.Body.Close()
			if r.Headers[TunnelHeader] != nil {
				t.Errorf("%s: tunnel header was not removed", name)
			}
			got <- name + " " + r.URI
			out, _ := json.Marshal(Response{Status: 200, Body: base64.StdEncoding.EncodeToString([]byte(name))})
			r2, _ := http.NewRequest("POST", srv.URL+APIPrefix+"/respond/"+r.ID, strings.NewReader(string(out)))
			r2.Header.Set("Authorization", "Bearer s")
			http.DefaultClient.Do(r2)
		}(name)
	}

	for _, name := range []string{"bob", "alice"} {
		req, _ := http.NewRequest("GET", srv.URL+"/for-"+name, nil)
		req.Header.Set(TunnelHeader, name)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if string(body) != name {
			t.Fatalf("request for %s was served by %q", name, body)
		}
	}
	seen := map[string]bool{<-got: true, <-got: true}
	if !seen["alice /for-alice"] || !seen["bob /for-bob"] {
		t.Fatalf("clients saw %v", seen)
	}

	// A tunnel with no client is not served by another's.
	req, _ := http.NewRequest("GET", srv.URL+"/x", nil)
	req.Header.Set(TunnelHeader, "carol")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("unconnected tunnel got %d", resp.StatusCode)
	}
}
