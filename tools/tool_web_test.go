package tools

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
)

func TestCleanDuckDuckGoURL(t *testing.T) {
	cases := map[string]string{
		"//duckduckgo.com/l/?uddg=https%3A%2F%2Fgo.dev%2Fdoc%2Fgo1.26&rut=abc": "https://go.dev/doc/go1.26",
		"https://example.com/article":                                          "https://example.com/article",
		"javascript:alert(1)":                                                  "",
		"/relative/path":                                                       "",
		"":                                                                     "",
	}
	for in, want := range cases {
		if got := cleanDuckDuckGoURL(in); got != want {
			t.Errorf("cleanDuckDuckGoURL(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestParseDuckDuckGoHTML(t *testing.T) {
	sample := `<!doctype html><html><body>
	<div class="result result--ad">
		<a class="result__a" href="https://ads.example.com">Sponsored Ad</a>
		<a class="result__snippet">Buy stuff</a>
	</div>
	<div class="result results_links">
		<h2 class="result__title">
			<a class="result__a" href="//duckduckgo.com/l/?uddg=https%3A%2F%2Fgo.dev%2Fdoc">Go Documentation</a>
		</h2>
		<a class="result__snippet">Official Go language documentation and release notes.</a>
	</div>
	<div class="result results_links">
		<h2 class="result__title">
			<a class="result__a" href="https://pkg.go.dev">pkg.go.dev</a>
		</h2>
		<div class="result__snippet">Go package discovery site.</div>
	</div>
	</body></html>`

	got, err := parseDuckDuckGoHTML(strings.NewReader(sample), 5)
	if err != nil {
		t.Fatalf("parseDuckDuckGoHTML: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("expected 2 non-ad results, got %d: %+v", len(got), got)
	}
	if got[0].Title != "Go Documentation" || got[0].URL != "https://go.dev/doc" || !strings.Contains(got[0].Snippet, "Official Go") {
		t.Errorf("unexpected first result: %+v", got[0])
	}
	if got[1].Title != "pkg.go.dev" || got[1].URL != "https://pkg.go.dev" {
		t.Errorf("unexpected second result: %+v", got[1])
	}
}

func TestParseDuckDuckGoLite(t *testing.T) {
	sample := `<!doctype html><html><body><table>
	<tr><td><a class="result-link" href="//duckduckgo.com/l/?uddg=https%3A%2F%2Fexample.org%2Fpage">Example Org</a></td></tr>
	<tr><td class="result-snippet">A concise snippet from lite mode.</td></tr>
	</table></body></html>`

	got, err := parseDuckDuckGoLite(strings.NewReader(sample), 5)
	if err != nil {
		t.Fatalf("parseDuckDuckGoLite: %v", err)
	}
	if len(got) != 1 || got[0].URL != "https://example.org/page" || got[0].Snippet != "A concise snippet from lite mode." {
		t.Fatalf("unexpected lite results: %+v", got)
	}
}

func TestWebSearchHandlerFallbackAndRateLimit(t *testing.T) {
	// 1. HTML endpoint returns 500 -> should fall back to Lite endpoint
	htmlSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer htmlSrv.Close()

	liteSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `<html><body><table>
			<tr><td><a class="result-link" href="https://alpaka.example/docs">Alpaka Docs</a></td></tr>
			<tr><td class="result-snippet">Local LLM runner docs.</td></tr>
		</table></body></html>`)
	}))
	defer liteSrv.Close()

	origHTML, origLite, origClient := ddgHTMLURL, ddgLiteURL, webSearchClient
	t.Cleanup(func() {
		ddgHTMLURL, ddgLiteURL, webSearchClient = origHTML, origLite, origClient
	})
	ddgHTMLURL = htmlSrv.URL
	ddgLiteURL = liteSrv.URL
	webSearchClient = liteSrv.Client()

	req := mcp.CallToolRequest{}
	req.Params.Name = "web_search"
	req.Params.Arguments = map[string]interface{}{"query": "alpaka docs", "max_results": float64(3)}

	res, err := webSearchHandler(context.Background(), req)
	if err != nil {
		t.Fatalf("webSearchHandler error: %v", err)
	}
	if res.IsError {
		t.Fatalf("expected fallback search success, got error: %s", resultText(res))
	}
	txt := resultText(res)
	if !strings.Contains(txt, "Alpaka Docs") || !strings.Contains(txt, "https://alpaka.example/docs") {
		t.Errorf("unexpected search output:\n%s", txt)
	}

	// 2. Bot challenge on HTML endpoint -> must fail cleanly without bypassing
	botSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, `<div class="anomaly-modal">Unfortunately, bots use DuckDuckGo too.</div>`)
	}))
	defer botSrv.Close()
	ddgHTMLURL = botSrv.URL

	res, err = webSearchHandler(context.Background(), req)
	if err != nil {
		t.Fatalf("webSearchHandler bot error: %v", err)
	}
	if !res.IsError || !strings.Contains(resultText(res), "rate-limited") {
		t.Errorf("expected rate-limit error on bot challenge, got IsError=%v text=%q", res.IsError, resultText(res))
	}
}

func TestValidateFetchURLAndSSRF(t *testing.T) {
	blocked := []string{
		"",
		"file:///etc/passwd",
		"ftp://example.com/file",
		"http://localhost:8081/v1/models",
		"http://sub.localhost/test",
		"http://myprinter.local/",
		"http://127.0.0.1:8081/",
		"http://10.0.0.1/",
		"http://192.168.1.1/",
		"http://169.254.169.254/latest/meta-data/",
		"http://100.64.0.1/",
		"http://[::1]:8080/",
	}
	for _, u := range blocked {
		if err := validateFetchURL(u); err == nil {
			t.Errorf("expected URL %q to be blocked", u)
		}
	}

	allowed := []string{
		"https://go.dev/doc/go1.26",
		"http://example.com/article?id=1",
	}
	for _, u := range allowed {
		if err := validateFetchURL(u); err != nil {
			t.Errorf("expected URL %q to be allowed, got %v", u, err)
		}
	}
}

func TestWebFetchHandlerReadabilityAndPagination(t *testing.T) {
	longBody := strings.Repeat("Alpaka makes running local GGUF language models simple and fast. ", 25)
	articleHTML := fmt.Sprintf(`<!doctype html>
<html>
<head><title>Alpaka Release Notes</title></head>
<body>
  <nav><a href="/">Home</a> <a href="/login">Sign In</a></nav>
  <script>var secretTracking = "ignore-me";</script>
  <article>
    <h1>Alpaka Release Notes</h1>
    <p>Welcome to the latest release of Alpaka with native web search and page fetching.</p>
    <p>%s</p>
  </article>
  <footer>Copyright 2026 All Rights Reserved</footer>
</body>
</html>`, longBody)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/article":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			fmt.Fprint(w, articleHTML)
		case "/plain":
			w.Header().Set("Content-Type", "text/plain")
			fmt.Fprint(w, "Plain text response line 1\n\n\n\nLine 2")
		case "/image":
			w.Header().Set("Content-Type", "image/png")
			w.Write([]byte{0x89, 0x50, 0x4e, 0x47})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	origClient, origAllow := webFetchClient, allowLocalFetchForTest
	t.Cleanup(func() {
		webFetchClient, allowLocalFetchForTest = origClient, origAllow
	})
	webFetchClient = srv.Client()
	allowLocalFetchForTest = true

	// 1. Readability extraction + pagination
	req := mcp.CallToolRequest{}
	req.Params.Name = "web_fetch"
	req.Params.Arguments = map[string]interface{}{
		"url":       srv.URL + "/article",
		"max_chars": float64(500),
		"offset":    float64(0),
	}
	res, err := webFetchHandler(context.Background(), req)
	if err != nil {
		t.Fatalf("webFetchHandler article: %v", err)
	}
	if res.IsError {
		t.Fatalf("unexpected article fetch error: %s", resultText(res))
	}
	txt := resultText(res)
	if !strings.Contains(txt, "Title: Alpaka Release Notes") {
		t.Errorf("expected article title in output:\n%s", txt)
	}
	if !strings.Contains(txt, "native web search") {
		t.Errorf("expected article body in output:\n%s", txt)
	}
	if strings.Contains(txt, "secretTracking") {
		t.Errorf("expected script contents to be stripped:\n%s", txt)
	}
	if !strings.Contains(txt, "offset=500") {
		t.Errorf("expected pagination hint offset=500:\n%s", txt)
	}

	// Second page with offset=500
	req.Params.Arguments = map[string]interface{}{
		"url":       srv.URL + "/article",
		"max_chars": float64(500),
		"offset":    float64(500),
	}
	res2, err := webFetchHandler(context.Background(), req)
	if err != nil || res2.IsError {
		t.Fatalf("second page fetch failed: err=%v res=%s", err, resultText(res2))
	}
	if !strings.Contains(resultText(res2), "characters 500-") {
		t.Errorf("expected range starting at 500, got:\n%s", resultText(res2))
	}

	// 2. Plain text support
	req.Params.Arguments = map[string]interface{}{"url": srv.URL + "/plain"}
	resPlain, err := webFetchHandler(context.Background(), req)
	if err != nil || resPlain.IsError {
		t.Fatalf("plain fetch failed: err=%v res=%s", err, resultText(resPlain))
	}
	if !strings.Contains(resultText(resPlain), "Plain text response line 1\n\nLine 2") {
		t.Errorf("unexpected plain text output: %q", resultText(resPlain))
	}

	// 3. Unsupported binary content type rejected
	req.Params.Arguments = map[string]interface{}{"url": srv.URL + "/image"}
	resImg, err := webFetchHandler(context.Background(), req)
	if err != nil {
		t.Fatalf("image fetch err: %v", err)
	}
	if !resImg.IsError || !strings.Contains(resultText(resImg), "unsupported content type") {
		t.Errorf("expected unsupported content type error, got IsError=%v text=%q", resImg.IsError, resultText(resImg))
	}
}
