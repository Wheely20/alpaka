package tools

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"golang.org/x/net/html"
)

const (
	defaultSearchMaxResults = 5
	hardSearchMaxResults    = 10
	maxSearchBodyBytes      = 1 * 1024 * 1024 // 1 MiB
	webUserAgent            = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"
)

var (
	ddgHTMLURL      = "https://html.duckduckgo.com/html/"
	ddgLiteURL      = "https://lite.duckduckgo.com/lite/"
	webSearchClient = &http.Client{Timeout: 15 * time.Second}

	errSearchRateLimited = errors.New("search was rate-limited or blocked by a bot challenge")
)

type searchResult struct {
	Title   string
	URL     string
	Snippet string
}

func init() {
	tool := mcp.NewTool("web_search",
		mcp.WithDescription("Searches the web using DuckDuckGo and returns top results with titles, URLs, and snippets. Use web_fetch on returned URLs when you need to read full page content."),
		mcp.WithString("query", mcp.Required(), mcp.Description("The search query.")),
		mcp.WithNumber("max_results", mcp.Description("Maximum number of results to return (default 5, max 10).")),
	)

	Register("web_search", &tool, webSearchHandler)
}

func webSearchHandler(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	args, ok := request.Params.Arguments.(map[string]interface{})
	if !ok {
		return mcp.NewToolResultError("Arguments could not be parsed."), nil
	}

	query, okQuery := args["query"].(string)
	query = strings.TrimSpace(query)
	if !okQuery || query == "" {
		return mcp.NewToolResultError("Parameter 'query' must be a non-empty string."), nil
	}

	maxResults := defaultSearchMaxResults
	if rawMax, exists := args["max_results"]; exists {
		if n, ok := asInt(rawMax); ok && n > 0 {
			maxResults = n
		}
	}
	if maxResults > hardSearchMaxResults {
		maxResults = hardSearchMaxResults
	}

	results, err := searchDuckDuckGo(ctx, query, maxResults)
	if err != nil {
		return mcp.NewToolResultError(fmt.Sprintf("Web search failed: %v", err)), nil
	}
	if len(results) == 0 {
		return mcp.NewToolResultText(fmt.Sprintf("No search results found for %q.", query)), nil
	}

	var b strings.Builder
	fmt.Fprintf(&b, "Search results for %q:\n\n", query)
	for i, r := range results {
		fmt.Fprintf(&b, "%d. %s\n", i+1, r.Title)
		fmt.Fprintf(&b, "   URL: %s\n", r.URL)
		if r.Snippet != "" {
			fmt.Fprintf(&b, "   %s\n", r.Snippet)
		}
		b.WriteString("\n")
	}
	b.WriteString("Tip: Use web_fetch with a URL above to read the full page content.")

	return mcp.NewToolResultText(strings.TrimRight(b.String(), "\n")), nil
}

func asInt(v interface{}) (int, bool) {
	switch n := v.(type) {
	case float64:
		return int(n), true
	case int:
		return n, true
	case int64:
		return int(n), true
	default:
		return 0, false
	}
}

func searchDuckDuckGo(ctx context.Context, query string, maxResults int) ([]searchResult, error) {
	results, err := fetchDuckDuckGoEndpoint(ctx, ddgHTMLURL, query, maxResults, parseDuckDuckGoHTML)
	if err == nil && len(results) > 0 {
		return results, nil
	}
	// If explicitly rate-limited/challenged, do not hammer a second endpoint.
	if errors.Is(err, errSearchRateLimited) {
		return nil, err
	}

	// Fallback to DuckDuckGo Lite if HTML endpoint failed or returned no parseable rows.
	liteResults, liteErr := fetchDuckDuckGoEndpoint(ctx, ddgLiteURL, query, maxResults, parseDuckDuckGoLite)
	if liteErr == nil && len(liteResults) > 0 {
		return liteResults, nil
	}
	if err != nil {
		return nil, err
	}
	if liteErr != nil {
		return nil, liteErr
	}
	return nil, nil
}

func fetchDuckDuckGoEndpoint(ctx context.Context, endpoint, query string, maxResults int, parser func(io.Reader, int) ([]searchResult, error)) ([]searchResult, error) {
	form := url.Values{}
	form.Set("q", query)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("User-Agent", webUserAgent)
	req.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8")
	req.Header.Set("Accept-Language", "en-US,en;q=0.9,de;q=0.8")

	resp, err := webSearchClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusAccepted || resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusForbidden {
		return nil, fmt.Errorf("%w (HTTP %d)", errSearchRateLimited, resp.StatusCode)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("unexpected HTTP status %d", resp.StatusCode)
	}

	bodyBytes, err := io.ReadAll(io.LimitReader(resp.Body, maxSearchBodyBytes))
	if err != nil {
		return nil, err
	}

	bodyStr := string(bodyBytes)
	if looksLikeBotChallenge(bodyStr) {
		return nil, errSearchRateLimited
	}

	return parser(strings.NewReader(bodyStr), maxResults)
}

func looksLikeBotChallenge(body string) bool {
	lower := strings.ToLower(body)
	return strings.Contains(lower, "anomaly-modal") ||
		strings.Contains(lower, "bots use duckduckgo too") ||
		strings.Contains(lower, "please complete the following challenge") ||
		strings.Contains(lower, "g-recaptcha")
}

// cleanDuckDuckGoURL unwraps DuckDuckGo redirect links (//duckduckgo.com/l/?uddg=...)
// and ensures only valid http/https destination URLs are returned.
func cleanDuckDuckGoURL(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if strings.HasPrefix(raw, "//") {
		raw = "https:" + raw
	}
	parsed, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	if strings.Contains(strings.ToLower(parsed.Host), "duckduckgo.com") && strings.HasPrefix(parsed.Path, "/l/") {
		if target := parsed.Query().Get("uddg"); target != "" {
			if decoded, err := url.Parse(target); err == nil && (decoded.Scheme == "http" || decoded.Scheme == "https") {
				return decoded.String()
			}
			return ""
		}
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return ""
	}
	return parsed.String()
}

func parseDuckDuckGoHTML(r io.Reader, maxResults int) ([]searchResult, error) {
	doc, err := html.Parse(r)
	if err != nil {
		return nil, err
	}

	var results []searchResult
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		if len(results) >= maxResults {
			return
		}
		if n.Type == html.ElementNode && n.Data == "div" && hasClass(n, "result") && !hasClass(n, "result--ad") && !hasClass(n, "results_links_deep_ad") {
			if res, ok := extractHTMLResultBlock(n); ok {
				results = append(results, res)
				return
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(doc)
	return results, nil
}

func extractHTMLResultBlock(block *html.Node) (searchResult, bool) {
	var title, href, snippet string

	var walk func(*html.Node)
	walk = func(n *html.Node) {
		if n.Type == html.ElementNode {
			if n.Data == "a" && hasClass(n, "result__a") && title == "" {
				title = normalizeInlineSpace(nodeText(n))
				href = cleanDuckDuckGoURL(getAttr(n, "href"))
			} else if (n.Data == "a" || n.Data == "div") && hasClass(n, "result__snippet") && snippet == "" {
				snippet = normalizeInlineSpace(nodeText(n))
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(block)

	if title == "" || href == "" {
		return searchResult{}, false
	}
	return searchResult{Title: title, URL: href, Snippet: snippet}, true
}

func parseDuckDuckGoLite(r io.Reader, maxResults int) ([]searchResult, error) {
	doc, err := html.Parse(r)
	if err != nil {
		return nil, err
	}

	var results []searchResult
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		if n.Type == html.ElementNode {
			if n.Data == "a" && hasClass(n, "result-link") {
				if len(results) < maxResults {
					title := normalizeInlineSpace(nodeText(n))
					href := cleanDuckDuckGoURL(getAttr(n, "href"))
					if title != "" && href != "" {
						results = append(results, searchResult{Title: title, URL: href})
					}
				}
			} else if n.Data == "td" && hasClass(n, "result-snippet") && len(results) > 0 {
				last := &results[len(results)-1]
				if last.Snippet == "" {
					last.Snippet = normalizeInlineSpace(nodeText(n))
				}
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(doc)
	return results, nil
}

func getAttr(n *html.Node, key string) string {
	for _, a := range n.Attr {
		if a.Key == key {
			return a.Val
		}
	}
	return ""
}

func hasClass(n *html.Node, target string) bool {
	cls := getAttr(n, "class")
	if cls == "" {
		return false
	}
	for _, field := range strings.Fields(cls) {
		if field == target {
			return true
		}
	}
	return false
}

func nodeText(n *html.Node) string {
	var b strings.Builder
	var walk func(*html.Node)
	walk = func(cur *html.Node) {
		if cur.Type == html.TextNode {
			b.WriteString(cur.Data)
		}
		for c := cur.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(n)
	return b.String()
}

func normalizeInlineSpace(s string) string {
	return strings.Join(strings.Fields(s), " ")
}
