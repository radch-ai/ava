package mcp

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// The catalog probe rides the same destination policy as a live
// connection: a registry-supplied URL must never become an SSRF hop to
// a loopback or private address.
func TestDiscoveryClientDeniesPrivateDestinations(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	hc := DiscoveryClient(srv.URL + "/mcp")
	req, err := http.NewRequest(http.MethodPost, srv.URL+"/mcp", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := hc.Do(req); err == nil {
		t.Fatal("discovery client reached a loopback destination")
	}
}
