package websearch

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

// A self-hosted search endpoint on a private address is not reachable through
// an outbound proxy, so the global proxy must not carry it. An explicit
// web-search.proxy-url still does, and "direct" is a proxy setting here too.
func TestSearXNGProxy(t *testing.T) {
	search := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"results":[{"url":"https://example.com","title":"found"}]}`))
	}))
	defer search.Close()
	proxied := 0
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		proxied++
		http.Error(w, "private address", http.StatusBadGateway)
	}))
	defer proxy.Close()

	for name, tc := range map[string]struct {
		cfg     Config
		proxied bool
	}{
		"global proxy, private endpoint": {Config{GlobalProxyURL: proxy.URL}, false},
		"explicit search proxy":          {Config{ProxyURL: proxy.URL}, true},
		"direct":                         {Config{ProxyURL: "direct", GlobalProxyURL: proxy.URL}, false},
	} {
		t.Run(name, func(t *testing.T) {
			proxied = 0
			tc.cfg.SearXNGEndpoint = search.URL
			got, err := searxngProvider{}.Search(context.Background(), tc.cfg, SearchRequest{Query: "q"}, ParsedQuery{})
			if (proxied > 0) != tc.proxied {
				t.Fatalf("went through the proxy %d times, want proxied=%v (err %v)", proxied, tc.proxied, err)
			}
			if !tc.proxied && (err != nil || len(got.Sources) != 1) {
				t.Fatalf("search = %+v, %v; want one source", got, err)
			}
		})
	}
}

func TestOtherSearchProvidersKeepTheGlobalProxy(t *testing.T) {
	proxied := 0
	proxy := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { proxied++ }))
	defer proxy.Close()
	response, err := httpClient(Config{GlobalProxyURL: proxy.URL}).Get("http://api.example.com/search")
	if err != nil {
		t.Fatal(err)
	}
	_ = response.Body.Close()
	if proxied != 1 {
		t.Fatalf("a public search API went through the global proxy %d times, want 1", proxied)
	}
}

// Without the refusal, a public service could make the server call an address on
// its own network, because private hosts are reached without the global proxy.
func TestSearchRedirects(t *testing.T) {
	reached := 0
	private := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reached++
		if r.URL.Path == "/moved" {
			http.Redirect(w, r, "/search", http.StatusFound)
		}
	}))
	defer private.Close()
	hops := 0
	// The proxy answers for every public host.
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hops++
		switch r.URL.Path {
		case "/private":
			http.Redirect(w, r, private.URL, http.StatusFound)
		case "/public":
			http.Redirect(w, r, "http://other.example.com/private", http.StatusFound)
		case "/moved":
			http.Redirect(w, r, "http://other.example.com/search", http.StatusFound)
		case "/loop":
			http.Redirect(w, r, "/loop", http.StatusFound)
		}
	}))
	defer proxy.Close()

	for name, tc := range map[string]struct {
		cfg           Config
		url           string
		ok            bool
		reached, hops int
	}{
		"public to private":           {Config{GlobalProxyURL: proxy.URL}, "http://api.example.com/private", false, 0, 1},
		"public, public, private":     {Config{GlobalProxyURL: proxy.URL}, "http://api.example.com/public", false, 0, 2},
		"public to private, explicit": {Config{ProxyURL: proxy.URL}, "http://api.example.com/private", false, 0, 1},
		"public to public":            {Config{GlobalProxyURL: proxy.URL}, "http://api.example.com/moved", true, 0, 2},
		"private to private":          {Config{GlobalProxyURL: proxy.URL}, private.URL + "/moved", true, 2, 0},
		"endless":                     {Config{GlobalProxyURL: proxy.URL}, "http://api.example.com/loop", false, 0, 10},
	} {
		t.Run(name, func(t *testing.T) {
			reached, hops = 0, 0
			response, err := httpClient(tc.cfg).Get(tc.url)
			if response != nil {
				_ = response.Body.Close()
			}
			if (err == nil) != tc.ok || reached != tc.reached || hops != tc.hops {
				t.Fatalf("err %v, private host reached %d times, proxy %d times; want ok=%v, %d, %d", err, reached, hops, tc.ok, tc.reached, tc.hops)
			}
		})
	}
}

func TestUnusableProxyFailsTheSearch(t *testing.T) {
	reached := 0
	search := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached++ }))
	defer search.Close()
	for name, cfg := range map[string]Config{
		"explicit": {ProxyURL: "proxy.example:8080"},
		"global":   {GlobalProxyURL: "ftp://proxy.example"},
	} {
		request, _ := http.NewRequest(http.MethodGet, "http://api.example.com/", nil)
		if proxy, err := proxyFor(cfg)(request); err == nil {
			t.Errorf("%s: proxy = %v, want an error", name, proxy)
		}
	}
	if response, err := httpClient(Config{ProxyURL: "proxy.example:8080"}).Get(search.URL); err == nil {
		_ = response.Body.Close()
		t.Error("the search went out without the configured proxy")
	}
	if reached != 0 {
		t.Errorf("reached the search service %d times, want 0", reached)
	}
}

func TestIsPrivateHost(t *testing.T) {
	for host, want := range map[string]bool{
		"127.0.0.1": true, "0.0.0.0": true, "::": true, "::1": true, "::ffff:10.0.0.1": true, "10.1.2.3": true, "172.16.0.1": true, "192.168.1.1": true,
		"169.254.1.1": true, "fe80::1%eth0": true, "fd00::1": true,
		"searxng": true, "localhost": true, "search.local": true, "a.localhost": true, "search.INTERNAL.": true,
		"8.8.8.8": false, "172.32.0.1": false, "2606:4700::1111": false, "::ffff:8.8.8.8": false,
		"api.example.com": false, "notlocal.example": false, "internal.example.com": false,
	} {
		if got := isPrivateHost(host); got != want {
			t.Errorf("isPrivateHost(%q) = %v, want %v", host, got, want)
		}
	}
}
