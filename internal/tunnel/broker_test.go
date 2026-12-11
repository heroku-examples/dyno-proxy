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
	broker.lastPoll = time.Now() // a client is about to poll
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
