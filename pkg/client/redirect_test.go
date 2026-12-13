package client

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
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
