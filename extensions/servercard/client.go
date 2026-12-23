// Copyright 2025 The Go MCP SDK Authors. All rights reserved.
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file.

package servercard

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
)

var (
	// ErrInsecureURL reports a plain HTTP URL that is not on a loopback host.
	ErrInsecureURL = errors.New("server card: URL must use https, or http on a loopback host")
	// ErrInvalidDocument reports a response that is not a valid Server Card or
	// AI Catalog.
	ErrInvalidDocument = errors.New("server card: invalid document")
)

var specVersionRE = regexp.MustCompile(`^\d+\.\d+$`)

// StatusError reports a response with an unexpected HTTP status.
type StatusError struct {
	URL        string
	StatusCode int
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("server card: GET %s: HTTP %d", e.URL, e.StatusCode)
}

// FetchOptions configures [FetchServerCard], [FetchCatalog] and
// [DiscoverServerCards].
type FetchOptions struct {
	// Client sends the requests. If nil, [http.DefaultClient] is used. Set it to
	// apply your own TLS, proxy, timeout or outbound network policy. Redirects
	// are never followed: a 3xx response is a [StatusError].
	Client *http.Client
	// NoRedirects confirms that Client, including its Transport, never follows
	// redirects. Without it, a card fetched with a non-nil Client gets no
	// TrustedOrigin, because a Transport could follow a redirect unseen.
	NoRedirects bool
	// ETag, if set, is sent as If-None-Match.
	ETag string
}

// CardResult is the result of [FetchServerCard].
type CardResult struct {
	// Card is the validated card. It is nil when NotModified is true.
	Card *ServerCard
	// ETag is the response's entity tag, if any.
	ETag string
	// NotModified reports a 304 response to a request with [FetchOptions.ETag].
	NotModified bool
	// TrustedOrigin is the origin the card was fetched from, such as
	// "https://example.com", if it was fetched over HTTPS with the default
	// client or with [FetchOptions.NoRedirects]. Otherwise it is empty. Pass it
	// to [TrustedExtensionsInfo].
	TrustedOrigin string
}

// CatalogResult is the result of [FetchCatalog].
type CatalogResult struct {
	// Catalog is the validated catalog. It is nil when NotModified is true.
	Catalog *Catalog
	// URL is the catalog's URL, against which relative entry URLs resolve.
	URL         string
	ETag        string
	NotModified bool
}

// DiscoveredCard is one Server Card entry of an AI Catalog.
type DiscoveredCard struct {
	Identifier string
	// Card is the validated card, or nil if Err is set.
	Card *ServerCard
	// TrustedOrigin is set as in [CardResult]. It is always empty for a card
	// inline in the catalog.
	TrustedOrigin string
	Err           error
}

// FetchServerCard fetches and validates the Server Card at rawURL, such as
// "https://example.com/mcp/server-card".
func FetchServerCard(ctx context.Context, rawURL string, opts *FetchOptions) (*CardResult, error) {
	var card ServerCard
	res, err := fetch(ctx, rawURL, MediaType, opts, &card)
	if err != nil || res.notModified {
		return &CardResult{ETag: res.etag, NotModified: res.notModified}, err
	}
	if err := card.Validate(); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidDocument, err)
	}
	return &CardResult{Card: &card, ETag: res.etag, TrustedOrigin: res.trustedOrigin}, nil
}

// FetchCatalog fetches and validates an AI Catalog. domainOrURL is a domain,
// such as "example.com", or an origin, whose catalog is fetched from
// [CatalogPath], or a full catalog URL.
func FetchCatalog(ctx context.Context, domainOrURL string, opts *FetchOptions) (*CatalogResult, error) {
	if !strings.Contains(domainOrURL, "://") {
		domainOrURL = "https://" + domainOrURL
	}
	u, err := url.Parse(domainOrURL)
	if err != nil {
		return nil, fmt.Errorf("server card: invalid catalog URL %q: %w", domainOrURL, err)
	}
	if u.Path == "" || u.Path == "/" {
		u.Path = CatalogPath
	}
	var catalog Catalog
	res, err := fetch(ctx, u.String(), CatalogMediaType, opts, &catalog)
	if err != nil || res.notModified {
		return &CatalogResult{URL: u.String(), ETag: res.etag, NotModified: res.notModified}, err
	}
	if !specVersionRE.MatchString(catalog.SpecVersion) || catalog.Entries == nil {
		return nil, fmt.Errorf("%w: catalog needs a Major.Minor specVersion and an entries array", ErrInvalidDocument)
	}
	return &CatalogResult{Catalog: &catalog, URL: u.String(), ETag: res.etag}, nil
}

// DiscoverServerCards returns the Server Card entries of catalog, which was
// fetched from catalogURL. It fetches each url entry, resolving a relative URL
// against catalogURL, and reads each data entry inline. A failing entry sets
// its Err and does not stop the others. [FetchOptions.ETag] is ignored.
func DiscoverServerCards(ctx context.Context, catalog *Catalog, catalogURL string, opts *FetchOptions) []DiscoveredCard {
	var cardOpts FetchOptions
	if opts != nil {
		cardOpts.Client, cardOpts.NoRedirects = opts.Client, opts.NoRedirects
	}
	base, baseErr := url.Parse(catalogURL)
	var cards []DiscoveredCard
	for _, entry := range catalog.Entries {
		if entry.Type != MediaType {
			continue
		}
		d := DiscoveredCard{Identifier: entry.Identifier}
		switch {
		case (entry.URL == "") == (entry.Data == nil):
			d.Err = fmt.Errorf("%w: entry needs exactly one of url and data", ErrInvalidDocument)
		case entry.Data != nil:
			var card ServerCard
			if err := json.Unmarshal(entry.Data, &card); err != nil {
				d.Err = fmt.Errorf("%w: %v", ErrInvalidDocument, err)
			} else if err := card.Validate(); err != nil {
				d.Err = fmt.Errorf("%w: %v", ErrInvalidDocument, err)
			} else {
				d.Card = &card
			}
		case baseErr != nil:
			d.Err = baseErr
		default:
			ref, err := base.Parse(entry.URL)
			if err != nil {
				d.Err = err
				break
			}
			res, err := FetchServerCard(ctx, ref.String(), &cardOpts)
			if err != nil {
				d.Err = err
				break
			}
			d.Card, d.TrustedOrigin = res.Card, res.TrustedOrigin
		}
		cards = append(cards, d)
	}
	return cards
}

// TrustedExtensionsInfo returns remote's extensionsInfo if a client may rely on
// it for a security decision, and nil otherwise. remoteURL is remote's URL
// after variable substitution, and trustedOrigin is the TrustedOrigin of the
// result that returned the card.
//
// The information is trusted only when remoteURL is an https URL on
// trustedOrigin. Because redirects are never followed, this is stricter than
// the extension, which allows a same-origin redirect.
func TrustedExtensionsInfo(remote Remote, remoteURL, trustedOrigin string) map[string]map[string]any {
	if trustedOrigin == "" {
		return nil
	}
	u, err := url.Parse(remoteURL)
	if err != nil || u.Scheme != "https" || origin(u) != trustedOrigin {
		return nil
	}
	return remote.ExtensionsInfo
}

type fetchResult struct {
	etag          string
	notModified   bool
	trustedOrigin string
}

func fetch(ctx context.Context, rawURL, mediaType string, opts *FetchOptions, v any) (fetchResult, error) {
	u, err := url.Parse(rawURL)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return fetchResult{}, fmt.Errorf("server card: invalid URL %q", rawURL)
	}
	if u.Scheme == "http" && !isLoopback(u.Hostname()) {
		return fetchResult{}, fmt.Errorf("%w: %s", ErrInsecureURL, rawURL)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return fetchResult{}, err
	}
	req.Header.Set("Accept", mediaType)
	client := *http.DefaultClient
	trustable := true
	if opts != nil {
		if opts.Client != nil {
			client, trustable = *opts.Client, opts.NoRedirects
		}
		if opts.ETag != "" {
			req.Header.Set("If-None-Match", opts.ETag)
		}
	}
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Do(req)
	if err != nil {
		return fetchResult{}, err
	}
	defer resp.Body.Close()
	res := fetchResult{etag: resp.Header.Get("ETag")}
	if resp.StatusCode == http.StatusNotModified && req.Header.Get("If-None-Match") != "" {
		res.notModified = true
		if res.etag == "" {
			res.etag = opts.ETag
		}
		return res, nil
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return fetchResult{}, &StatusError{URL: rawURL, StatusCode: resp.StatusCode}
	}
	if err := json.NewDecoder(resp.Body).Decode(v); err != nil {
		return fetchResult{}, fmt.Errorf("%w: %v", ErrInvalidDocument, err)
	}
	if trustable && u.Scheme == "https" {
		res.trustedOrigin = origin(u)
	}
	return res, nil
}

func origin(u *url.URL) string {
	host := strings.ToLower(u.Hostname())
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	if port := u.Port(); port != "" && !(u.Scheme == "https" && port == "443") && !(u.Scheme == "http" && port == "80") {
		host += ":" + port
	}
	return strings.ToLower(u.Scheme) + "://" + host
}

func isLoopback(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
