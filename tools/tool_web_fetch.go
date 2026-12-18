package tools

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"

	readability "codeberg.org/readeck/go-readability/v2"
	"github.com/mark3labs/mcp-go/mcp"
	"golang.org/x/net/html"
)

const (
	defaultFetchMaxChars = 8000
	minFetchMaxChars     = 500
	hardFetchMaxChars    = 32000
	maxFetchBodyBytes    = 2 * 1024 * 1024 // 2 MiB
	maxFetchRedirects    = 10
)

var (
	cgnatPrefix = netip.MustParsePrefix("100.64.0.0/10")

	// webFetchClient is used by web_fetch and enforces SSRF protection by default.
	// Unit tests inside package tools may swap this client to reach httptest servers.
	webFetchClient = newSafeFetchClient()

	// allowLocalFetchForTest is only toggled in unit tests to allow httptest URLs.
	allowLocalFetchForTest = false
)

func init() {
	tool := mcp.NewTool("web_fetch",
		mcp.WithDescription("Fetches a web page by URL and extracts its readable main content (using Mozilla Readability). Supports reading long pages in chunks via offset and max_chars."),
		mcp.WithString("url", mcp.Required(), mcp.Description("The http:// or https:// URL to fetch.")),
		mcp.WithNumber("max_chars", mcp.Description("Maximum characters to return (default 8000, range 500-32000).")),
		mcp.WithNumber("offset", mcp.Description("Optional character offset for reading subsequent sections of a long page (default 0).")),
	)

	Register("web_fetch", &tool, webFetchHandler)
}

func newSafeFetchClient() *http.Client {
	dialer := &net.Dialer{
		Timeout:   10 * time.Second,
		KeepAlive: 30 * time.Second,
	}
	transport := &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           safeDialContext(dialer),
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          10,
		IdleConnTimeout:       30 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	}
	return &http.Client{
		Timeout:   20 * time.Second,
		Transport: transport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= maxFetchRedirects {
				return fmt.Errorf("stopped after %d redirects", maxFetchRedirects)
			}
			return validateFetchURL(req.URL.String())
		},
	}
}

func safeDialContext(dialer *net.Dialer) func(ctx context.Context, network, addr string) (net.Conn, error) {
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, err
		}

		// If host is already an IP literal, validate it directly.
		if ip := net.ParseIP(host); ip != nil {
			if isDisallowedIP(ip) {
				return nil, fmt.Errorf("access to local or private IP %s is blocked", ip.String())
			}
			return dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
		}

		ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
		if err != nil {
			return nil, err
		}
		if len(ips) == 0 {
			return nil, fmt.Errorf("could not resolve host %q", host)
		}

		for _, ipAddr := range ips {
			if isDisallowedIP(ipAddr.IP) {
				return nil, fmt.Errorf("access to host %q resolving to private/local IP %s is blocked", host, ipAddr.IP.String())
			}
		}

		var lastErr error
		for _, ipAddr := range ips {
			conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(ipAddr.IP.String(), port))
			if err == nil {
				return conn, nil
			}
			lastErr = err
		}
		return nil, lastErr
	}
}

func isDisallowedIP(ip net.IP) bool {
	if ip == nil {
		return true
	}
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsMulticast() || ip.IsUnspecified() {
		return true
	}
	addr, ok := netip.AddrFromSlice(ip)
	if !ok {
		return true
	}
	addr = addr.Unmap()
	if cgnatPrefix.Contains(addr) {
		return true
	}
	return false
}

func validateFetchURL(rawURL string) error {
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" {
		return errors.New("URL must not be empty")
	}
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return fmt.Errorf("invalid URL: %w", err)
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return fmt.Errorf("unsupported URL scheme %q (only http and https are allowed)", parsed.Scheme)
	}
	host := strings.ToLower(parsed.Hostname())
	if host == "" {
		return errors.New("URL must include a hostname")
	}
	if !allowLocalFetchForTest {
		if host == "localhost" || strings.HasSuffix(host, ".localhost") || strings.HasSuffix(host, ".local") {
			return fmt.Errorf("access to local host %q is blocked", host)
		}
		if ip := net.ParseIP(host); ip != nil && isDisallowedIP(ip) {
			return fmt.Errorf("access to local or private IP %s is blocked", ip.String())
		}
	}
	return nil
}

func webFetchHandler(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	args, ok := request.Params.Arguments.(map[string]interface{})
	if !ok {
		return mcp.NewToolResultError("Arguments could not be parsed."), nil
	}

	rawURL, okURL := args["url"].(string)
	rawURL = strings.TrimSpace(rawURL)
	if !okURL || rawURL == "" {
		return mcp.NewToolResultError("Parameter 'url' must be a non-empty string."), nil
	}

	if err := validateFetchURL(rawURL); err != nil {
		return mcp.NewToolResultError(fmt.Sprintf("Invalid URL: %v", err)), nil
	}

	maxChars := defaultFetchMaxChars
	if rawMax, exists := args["max_chars"]; exists {
		if n, ok := asInt(rawMax); ok && n > 0 {
			maxChars = n
		}
	}
	if maxChars < minFetchMaxChars {
		maxChars = minFetchMaxChars
	}
	if maxChars > hardFetchMaxChars {
		maxChars = hardFetchMaxChars
	}

	offset := 0
	if rawOffset, exists := args["offset"]; exists {
		if n, ok := asInt(rawOffset); ok && n > 0 {
			offset = n
		}
	}

	page, err := fetchWebPage(ctx, rawURL)
	if err != nil {
		return mcp.NewToolResultError(fmt.Sprintf("Could not fetch page: %v", err)), nil
	}

	runes := []rune(page.Content)
	totalRunes := len(runes)
	if totalRunes == 0 {
		return mcp.NewToolResultText(fmt.Sprintf("URL: %s\n\n(No readable text content found on this page.)", page.URL)), nil
	}

	if offset >= totalRunes {
		return mcp.NewToolResultText(fmt.Sprintf("URL: %s\nOffset %d is past the end of the page (total %d characters).", page.URL, offset, totalRunes)), nil
	}

	end := offset + maxChars
	if end > totalRunes {
		end = totalRunes
	}
	chunk := string(runes[offset:end])

	var out strings.Builder
	if page.Title != "" {
		fmt.Fprintf(&out, "Title: %s\n", page.Title)
	}
	if page.Byline != "" {
		fmt.Fprintf(&out, "Author: %s\n", page.Byline)
	}
	fmt.Fprintf(&out, "URL: %s\n", page.URL)
	if offset > 0 || end < totalRunes {
		fmt.Fprintf(&out, "Range: characters %d-%d of %d", offset, end, totalRunes)
		if end < totalRunes {
			fmt.Fprintf(&out, " (call web_fetch with offset=%d to read more)", end)
		}
		out.WriteString("\n")
	}
	out.WriteString("\n")
	out.WriteString(chunk)

	return mcp.NewToolResultText(out.String()), nil
}

type fetchedPage struct {
	Title   string
	Byline  string
	URL     string
	Content string
}

func fetchWebPage(ctx context.Context, rawURL string) (fetchedPage, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return fetchedPage{}, err
	}
	req.Header.Set("User-Agent", webUserAgent)
	req.Header.Set("Accept", "text/html,application/xhtml+xml,text/plain,text/markdown,application/json;q=0.9,*/*;q=0.5")
	req.Header.Set("Accept-Language", "en-US,en;q=0.9,de;q=0.8")

	resp, err := webFetchClient.Do(req)
	if err != nil {
		return fetchedPage{}, err
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		return fetchedPage{}, fmt.Errorf("HTTP %d %s", resp.StatusCode, http.StatusText(resp.StatusCode))
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxFetchBodyBytes))
	if err != nil {
		return fetchedPage{}, err
	}

	finalURL := resp.Request.URL
	mediaType := "text/html"
	if ct := resp.Header.Get("Content-Type"); ct != "" {
		if mt, _, err := mime.ParseMediaType(ct); err == nil && mt != "" {
			mediaType = strings.ToLower(mt)
		}
	}

	switch {
	case mediaType == "text/plain",
		mediaType == "text/markdown",
		mediaType == "application/json",
		mediaType == "application/xml",
		mediaType == "text/xml",
		strings.HasSuffix(mediaType, "+json"),
		strings.HasSuffix(mediaType, "+xml") && mediaType != "application/xhtml+xml":
		return fetchedPage{
			URL:     finalURL.String(),
			Content: cleanExtractedText(string(body)),
		}, nil

	case mediaType == "text/html", mediaType == "application/xhtml+xml":
		title, byline, content := extractReadableHTML(body, finalURL)
		return fetchedPage{
			Title:   title,
			Byline:  byline,
			URL:     finalURL.String(),
			Content: content,
		}, nil

	default:
		return fetchedPage{}, fmt.Errorf("unsupported content type %q", mediaType)
	}
}

func extractReadableHTML(body []byte, pageURL *url.URL) (title, byline, content string) {
	article, err := readability.FromReader(bytes.NewReader(body), pageURL)
	if err == nil {
		title = strings.TrimSpace(article.Title())
		byline = strings.TrimSpace(article.Byline())
		if article.Node != nil {
			var buf bytes.Buffer
			if renderErr := article.RenderText(&buf); renderErr == nil {
				content = cleanExtractedText(buf.String())
			}
		}
	}

	// Fallback to plain DOM text extraction if Readability couldn't find an article body
	// (e.g. non-article pages, simple docs, lists).
	if len([]rune(content)) < 80 {
		fallbackTitle, fallbackText := extractPlainTextFromHTML(body)
		if title == "" {
			title = fallbackTitle
		}
		if len([]rune(fallbackText)) > len([]rune(content)) {
			content = fallbackText
		}
	}

	return title, byline, content
}

func extractPlainTextFromHTML(body []byte) (title, text string) {
	doc, err := html.Parse(bytes.NewReader(body))
	if err != nil {
		return "", ""
	}

	var b strings.Builder
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		if n.Type == html.ElementNode {
			switch n.Data {
			case "script", "style", "noscript", "svg", "nav", "footer", "aside", "iframe":
				return
			case "title":
				if title == "" {
					title = normalizeInlineSpace(nodeText(n))
				}
				return
			case "br":
				b.WriteString("\n")
				return
			case "p", "div", "section", "article", "h1", "h2", "h3", "h4", "h5", "h6", "li", "tr", "pre", "blockquote":
				b.WriteString("\n")
			}
		}
		if n.Type == html.TextNode {
			b.WriteString(n.Data)
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
		if n.Type == html.ElementNode {
			switch n.Data {
			case "p", "h1", "h2", "h3", "h4", "h5", "h6", "li", "tr", "pre", "blockquote", "section", "article":
				b.WriteString("\n")
			}
		}
	}
	walk(doc)
	return title, cleanExtractedText(b.String())
}

// cleanExtractedText normalizes line endings, trims trailing/leading whitespace per line,
// and collapses runs of 3+ blank lines down to a single blank line.
func cleanExtractedText(s string) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	rawLines := strings.Split(s, "\n")

	var out []string
	blankRun := 0
	for _, line := range rawLines {
		cleaned := strings.TrimSpace(line)
		if cleaned == "" {
			blankRun++
			if blankRun <= 1 && len(out) > 0 {
				out = append(out, "")
			}
			continue
		}
		blankRun = 0
		out = append(out, cleaned)
	}
	return strings.TrimSpace(strings.Join(out, "\n"))
}
