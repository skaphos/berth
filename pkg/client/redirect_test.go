package client

import (
	"context"
	"crypto/tls"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// A redirect from the https API server to plain http must not be followed:
// net/http would carry the bearer token along to the same host in cleartext.
func TestRefusesHTTPSToHTTPRedirect(t *testing.T) {
	var plainHits atomic.Int32
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		plainHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer plain.Close()

	tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, plain.URL+r.URL.Path, http.StatusTemporaryRedirect)
	}))
	defer tlsSrv.Close()

	err := New(tlsSrv.URL, WithHTTPClient(tlsSrv.Client())).Ping(context.Background())
	if err == nil || !strings.Contains(err.Error(), "refusing redirect from https") {
		t.Fatalf("Ping error = %v, want the https -> http redirect refused", err)
	}
	if n := plainHits.Load(); n != 0 {
		t.Fatalf("plain-http server received %d request(s); the redirect must not be followed", n)
	}
}

func TestFollowsHTTPSToHTTPSRedirect(t *testing.T) {
	tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			http.Redirect(w, r, "/moved/healthz", http.StatusTemporaryRedirect)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer tlsSrv.Close()

	if err := New(tlsSrv.URL, WithHTTPClient(tlsSrv.Client())).Ping(context.Background()); err != nil {
		t.Fatalf("Ping across an https redirect: %v", err)
	}
}

// A client supplied through WithHTTPClient may be shared: installing the
// redirect policy, a TLS config or a timeout must not alter it or its
// transport, which would change behaviour for its other users and race with
// their requests.
func TestDoesNotMutateSuppliedHTTPClient(t *testing.T) {
	transport := &http.Transport{}
	supplied := &http.Client{Transport: transport, Timeout: time.Minute}

	cfg := &tls.Config{MinVersion: tls.VersionTLS13}
	c := New("https://berth.example", WithHTTPClient(supplied), WithTLSConfig(cfg), WithTimeout(time.Second))

	if supplied.CheckRedirect != nil {
		t.Error("New installed its redirect policy on the caller's client")
	}
	if supplied.Timeout != time.Minute {
		t.Errorf("caller's client Timeout = %v, want it left at 1m", supplied.Timeout)
	}
	// net/http may lazily fill in the original's ALPN settings (Clone runs
	// its HTTP/2 setup), so check only that our config never lands there.
	if supplied.Transport != transport || transport.TLSClientConfig == cfg {
		t.Error("WithTLSConfig altered the caller's transport")
	}
	if got := c.httpClient.Transport.(*http.Transport).TLSClientConfig; got != cfg {
		t.Error("the Client's own transport must carry the TLS config")
	}
	if c.httpClient.CheckRedirect == nil || c.httpClient.Timeout != time.Second {
		t.Error("the Client's own copy must still carry the redirect policy and timeout")
	}
}
