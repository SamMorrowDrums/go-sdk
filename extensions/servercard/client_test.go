// Copyright 2025 The Go MCP SDK Authors. All rights reserved.
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file.

package servercard

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

var probeInfo = map[string]map[string]any{"com.example/probe": {"key": "value"}}

// newCardServer serves a card whose remote is on the server's own origin at
// /mcp/server-card, its AI Catalog, and extra test routes.
func newCardServer(t *testing.T, tls bool, extra map[string]http.HandlerFunc) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	srv := httptest.NewUnstartedServer(mux)
	if tls {
		srv.StartTLS()
	} else {
		srv.Start()
	}
	t.Cleanup(srv.Close)
	card := testCard(t, WithRemotes(Remote{Type: RemoteTypeStreamableHTTP, URL: srv.URL + "/mcp", ExtensionsInfo: probeInfo}))
	h, err := NewHandler(card, srv.URL+"/mcp")
	if err != nil {
		t.Fatal(err)
	}
	inline, err := json.Marshal(card)
	if err != nil {
		t.Fatal(err)
	}
	catalog, err := NewCatalogHandler([]CatalogEntry{
		{Identifier: "urn:air:example.com:mcp:url", URL: srv.URL + "/mcp/server-card"},
		{Identifier: "urn:air:example.com:mcp:inline", Data: inline},
		{Identifier: "urn:air:example.com:mcp:missing", URL: srv.URL + "/missing"},
		{Identifier: "urn:air:example.com:skill:review", Type: "application/agent-skills+zip", URL: srv.URL + "/review.zip"},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	mux.Handle("/mcp/server-card", h)
	mux.Handle(CatalogPath, catalog)
	for path, f := range extra {
		mux.HandleFunc(path, f)
	}
	return srv
}

func TestFetchServerCard(t *testing.T) {
	var accept string
	srv := newCardServer(t, true, map[string]http.HandlerFunc{
		"/redirect": func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "/mcp/server-card", http.StatusFound)
		},
		"/invalid": func(w http.ResponseWriter, r *http.Request) {
			accept = r.Header.Get("Accept")
			w.Write([]byte(`{"name":"dice"}`))
		},
	})
	plain := newCardServer(t, false, nil)
	opts := &FetchOptions{Client: srv.Client(), NoRedirects: true}

	tests := []struct {
		name        string
		url         string
		wantTrusted string
		wantErr     error
		wantStatus  int
	}{
		{"same-origin HTTPS", srv.URL + "/mcp/server-card", srv.URL, nil, 0},
		{"redirect", srv.URL + "/redirect", "", nil, http.StatusFound},
		{"loopback HTTP", plain.URL + "/mcp/server-card", "", nil, 0},
		{"non-loopback HTTP", "http://example.com/mcp/server-card", "", ErrInsecureURL, 0},
		{"invalid card", srv.URL + "/invalid", "", ErrInvalidDocument, 0},
		{"not found", srv.URL + "/missing", "", nil, http.StatusNotFound},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res, err := FetchServerCard(context.Background(), tt.url, opts)
			var status *StatusError
			switch {
			case tt.wantStatus != 0:
				if !errors.As(err, &status) || status.StatusCode != tt.wantStatus {
					t.Fatalf("error = %v, want HTTP %d", err, tt.wantStatus)
				}
			case tt.wantErr != nil:
				if !errors.Is(err, tt.wantErr) {
					t.Fatalf("error = %v, want %v", err, tt.wantErr)
				}
			case err != nil:
				t.Fatalf("FetchServerCard() error = %v", err)
			case res.Card == nil || res.TrustedOrigin != tt.wantTrusted:
				t.Fatalf("result = %+v, want a card with TrustedOrigin %q", res, tt.wantTrusted)
			}
		})
	}
	if accept != MediaType {
		t.Errorf("Accept = %q, want %q", accept, MediaType)
	}

	first, err := FetchServerCard(context.Background(), srv.URL+"/mcp/server-card", opts)
	if err != nil || first.ETag == "" {
		t.Fatalf("FetchServerCard() = %+v, %v; want an ETag", first, err)
	}
	again, err := FetchServerCard(context.Background(), srv.URL+"/mcp/server-card", &FetchOptions{Client: srv.Client(), ETag: first.ETag})
	if err != nil || !again.NotModified || again.Card != nil || again.ETag != first.ETag {
		t.Fatalf("conditional FetchServerCard() = %+v, %v; want NotModified", again, err)
	}
	unconfirmed, err := FetchServerCard(context.Background(), srv.URL+"/mcp/server-card", &FetchOptions{Client: srv.Client()})
	if err != nil || unconfirmed.Card == nil || unconfirmed.TrustedOrigin != "" {
		t.Fatalf("FetchServerCard() without NoRedirects = %+v, %v; want an untrusted card", unconfirmed, err)
	}
}

func TestTrustedExtensionsInfo(t *testing.T) {
	remote := Remote{Type: RemoteTypeStreamableHTTP, URL: "https://{host}/mcp", ExtensionsInfo: probeInfo}
	tests := []struct {
		name, remoteURL, origin string
		want                    bool
	}{
		{"same origin", "https://example.com/mcp", "https://example.com", true},
		{"default port", "https://EXAMPLE.com:443/mcp", "https://example.com", true},
		{"other origin", "https://other.example.com/mcp", "https://example.com", false},
		{"other port", "https://example.com:8443/mcp", "https://example.com", false},
		{"no trusted origin", "https://example.com/mcp", "", false},
		{"HTTP remote", "http://example.com/mcp", "http://example.com", false},
		{"unsubstituted template", "https://{host}/mcp", "https://example.com", false},
	}
	for _, tt := range tests {
		if got := TrustedExtensionsInfo(remote, tt.remoteURL, tt.origin); (got != nil) != tt.want {
			t.Errorf("%s: TrustedExtensionsInfo() = %v, want trusted %t", tt.name, got, tt.want)
		}
	}
}

func TestDiscoverServerCards(t *testing.T) {
	srv := newCardServer(t, true, nil)
	opts := &FetchOptions{Client: srv.Client(), NoRedirects: true}
	for _, domainOrURL := range []string{srv.URL, srv.URL + CatalogPath, strings.TrimPrefix(srv.URL, "https://")} {
		res, err := FetchCatalog(context.Background(), domainOrURL, opts)
		if err != nil || res.Catalog.SpecVersion != "1.0" || res.URL != srv.URL+CatalogPath {
			t.Fatalf("FetchCatalog(%q) = %+v, %v", domainOrURL, res, err)
		}
	}
	res, err := FetchCatalog(context.Background(), srv.URL, opts)
	if err != nil {
		t.Fatal(err)
	}

	cards := DiscoverServerCards(context.Background(), res.Catalog, res.URL, opts)
	want := []struct {
		identifier, trusted string
		wantErr             bool
	}{
		{"urn:air:example.com:mcp:url", srv.URL, false},
		{"urn:air:example.com:mcp:inline", "", false},
		{"urn:air:example.com:mcp:missing", "", true},
	}
	if len(cards) != len(want) {
		t.Fatalf("DiscoverServerCards() = %+v, want %d Server Card entries", cards, len(want))
	}
	for i, w := range want {
		c := cards[i]
		if c.Identifier != w.identifier || c.TrustedOrigin != w.trusted || (c.Err != nil) != w.wantErr || (c.Card == nil) != w.wantErr {
			t.Errorf("entry %d = %+v, want %+v", i, c, w)
		}
	}
	remote := cards[1].Card.Remotes[0]
	if TrustedExtensionsInfo(remote, remote.URL, cards[1].TrustedOrigin) != nil {
		t.Error("inline card's extensionsInfo was trusted")
	}
	remote = cards[0].Card.Remotes[0]
	if TrustedExtensionsInfo(remote, remote.URL, cards[0].TrustedOrigin) == nil {
		t.Error("same-origin card's extensionsInfo was not trusted")
	}
}
