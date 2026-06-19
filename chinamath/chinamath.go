// Package chinamath is the library behind the cmath command line:
// the HTTP client and typed data models for CJOE-hosted Chinese math journals.
//
// The CJOE (Chinese Journal Online Environment) platform hosts several Chinese
// academic math journals under *.cjoe.ac.cn. This package provides a client
// that respects CJOE's Referer requirement, handles the two URL patterns
// (Jwk_/jweb_ prefix vs. direct slug), and parses volume/article HTML.
//
// All article metadata is publicly accessible. Full-text PDFs require
// institutional access (not implemented here).
package chinamath

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/html"
	"golang.org/x/text/encoding/simplifiedchinese"
	"golang.org/x/text/transform"
)

// DefaultDelay is the minimum gap between requests.
const DefaultDelay = 500 * time.Millisecond

// DefaultTimeout is the request timeout. CJOE servers can be slow.
const DefaultTimeout = 180 * time.Second

// ErrNotFound is returned when the page returns HTTP 404.
var ErrNotFound = errors.New("not found")

// ErrInstitutionalAccess is returned when content requires institutional login (HTTP 403).
var ErrInstitutionalAccess = errors.New("full-text access requires an institutional subscription")

// JournalSeed describes a CJOE-hosted journal (static configuration).
type JournalSeed struct {
	Slug       string // e.g. "sxxb_en"
	PathPrefix string // "Jwk_", "jweb_", or ""
	Lang       string // "EN" or "CN"
	Name       string // English name
	NameCN     string // Chinese name
	ISSN       string
	Host       string // e.g. "actamath.cjoe.ac.cn"
}

// BaseURL constructs the journal's base URL from its seed configuration.
func (j JournalSeed) BaseURL() string {
	if j.PathPrefix == "" {
		return "https://" + j.Host + "/" + j.Slug
	}
	return "https://" + j.Host + "/" + j.PathPrefix + j.Slug
}

// LangPath returns "EN" or "CN" for use in URL construction.
func (j JournalSeed) LangPath() string {
	if j.Lang == "CN" {
		return "CN"
	}
	return "EN"
}

// Journal is a runtime record returned by the journals command.
type Journal struct {
	Slug     string `json:"slug"`
	Name     string `json:"name"`
	NameCN   string `json:"name_cn"`
	ISSN     string `json:"issn"`
	Host     string `json:"host"`
	Language string `json:"language"`
	BaseURL  string `json:"base_url"`
}

// Volume is one issue/volume entry from the journal's volume list.
type Volume struct {
	Journal string `json:"journal"`
	Year    int    `json:"year"`
	Volume  int    `json:"volume"`
	Issue   int    `json:"issue"`
	URL     string `json:"url"`
}

// Article is article metadata from a journal issue's article list page.
type Article struct {
	Journal string `json:"journal"`
	Year    int    `json:"year"`
	Volume  int    `json:"volume"`
	Issue   int    `json:"issue"`
	Title   string `json:"title"`
	Authors string `json:"authors"`
	Pages   string `json:"pages"`
	DOI     string `json:"doi"`
	URL     string `json:"url"`
}

// ArticleDetail extends Article with abstract and keywords.
type ArticleDetail struct {
	Article
	Abstract string   `json:"abstract"`
	Keywords []string `json:"keywords"`
}

// SeedJournals is the static list of known CJOE-hosted math journals.
var SeedJournals = []JournalSeed{
	{Slug: "sxxb_cn", PathPrefix: "Jwk_", Lang: "CN", Name: "Acta Mathematica Sinica, Chinese Series", NameCN: "数学学报", ISSN: "0583-1431", Host: "actamath.cjoe.ac.cn"},
	{Slug: "sxxb_en", PathPrefix: "Jwk_", Lang: "EN", Name: "Acta Mathematica Sinica, English Series", NameCN: "数学学报(英文版)", ISSN: "1439-8516", Host: "actamath.cjoe.ac.cn"},
	{Slug: "yysxxb_en", PathPrefix: "jweb_", Lang: "EN", Name: "Acta Mathematicae Applicatae Sinica, English Series", NameCN: "应用数学学报(英文版)", ISSN: "0168-9673", Host: "applmath.cjoe.ac.cn"},
	{Slug: "yysxxb", PathPrefix: "jweb_", Lang: "CN", Name: "Acta Mathematicae Applicatae Sinica", NameCN: "应用数学学报", ISSN: "0254-7791", Host: "applmath.cjoe.ac.cn"},
	{Slug: "jcm", PathPrefix: "", Lang: "EN", Name: "Journal of Computational Mathematics", NameCN: "计算数学(英文版)", ISSN: "0254-9409", Host: "computmath.cjoe.ac.cn"},
	{Slug: "szjs", PathPrefix: "", Lang: "CN", Name: "Mathematica Numerica Sinica", NameCN: "数值计算与计算机应用", ISSN: "1000-3266", Host: "computmath.cjoe.ac.cn"},
	{Slug: "xtkxysx", PathPrefix: "jweb_", Lang: "CN", Name: "Journal of Systems Science and Mathematical Sciences", NameCN: "系统科学与数学", ISSN: "1000-0577", Host: "sysmath.cjoe.ac.cn"},
	{Slug: "jssc", PathPrefix: "", Lang: "EN", Name: "Journal of Systems Science and Complexity", NameCN: "系统科学与复杂性(英文)", ISSN: "1009-6124", Host: "sysmath.cjoe.ac.cn"},
}

// FindJournal returns the JournalSeed with the given slug.
func FindJournal(slug string) (JournalSeed, bool) {
	for _, j := range SeedJournals {
		if j.Slug == slug {
			return j, true
		}
	}
	return JournalSeed{}, false
}

// AllJournals converts SeedJournals to Journal records for output.
func AllJournals() []Journal {
	out := make([]Journal, len(SeedJournals))
	for i, s := range SeedJournals {
		lang := "English"
		if s.Lang == "CN" {
			lang = "Chinese"
		}
		out[i] = Journal{
			Slug:     s.Slug,
			Name:     s.Name,
			NameCN:   s.NameCN,
			ISSN:     s.ISSN,
			Host:     s.Host,
			Language: lang,
			BaseURL:  s.BaseURL(),
		}
	}
	return out
}

// Client talks to CJOE over HTTP with rate limiting and retries.
// It sets the required Referer header per CJOE's nginx rules.
type Client struct {
	http    *http.Client
	delay   time.Duration
	retries int
	mu      sync.Mutex
	last    time.Time
}

// NewClient returns a Client with the given delay and timeout.
func NewClient(delay, timeout time.Duration) *Client {
	if delay <= 0 {
		delay = DefaultDelay
	}
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	return &Client{
		http:    &http.Client{Timeout: timeout},
		delay:   delay,
		retries: 3,
	}
}

// cjoeReferer computes the Referer value for a given CJOE URL.
// Pattern A (Jwk_/jweb_ prefix): root host referer.
// Pattern B (direct slug): host/slug/ referer.
func cjoeReferer(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return rawURL
	}
	parts := strings.SplitN(strings.TrimPrefix(u.Path, "/"), "/", 3)
	if len(parts) == 0 || parts[0] == "" {
		return "https://" + u.Host + "/"
	}
	first := parts[0]
	if strings.HasPrefix(first, "Jwk_") || strings.HasPrefix(first, "jweb_") {
		return "https://" + u.Host + "/"
	}
	return "https://" + u.Host + "/" + first + "/"
}

func (c *Client) fetch(ctx context.Context, rawURL string) ([]byte, error) {
	var lastErr error
	for attempt := 0; attempt <= c.retries; attempt++ {
		if attempt > 0 {
			wait := time.Duration(attempt) * 2 * time.Second
			if wait > 10*time.Second {
				wait = 10 * time.Second
			}
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(wait):
			}
		}
		body, retry, err := c.do(ctx, rawURL)
		if err == nil {
			return body, nil
		}
		lastErr = err
		if !retry {
			return nil, err
		}
	}
	return nil, fmt.Errorf("fetch %s: %w", rawURL, lastErr)
}

func (c *Client) do(ctx context.Context, rawURL string) ([]byte, bool, error) {
	c.mu.Lock()
	if wait := c.delay - time.Since(c.last); wait > 0 {
		c.mu.Unlock()
		select {
		case <-ctx.Done():
			return nil, false, ctx.Err()
		case <-time.After(wait):
		}
		c.mu.Lock()
	}
	c.last = time.Now()
	c.mu.Unlock()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, false, err
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/124.0.0.0 Safari/537.36")
	req.Header.Set("Accept", "text/html,application/xhtml+xml,*/*")
	req.Header.Set("Accept-Language", "zh-CN,zh;q=0.9,en;q=0.8")
	req.Header.Set("Referer", cjoeReferer(rawURL))

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, true, err
	}
	defer func() { _ = resp.Body.Close() }()

	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusNotFound:
		return nil, false, ErrNotFound
	case http.StatusForbidden:
		return nil, false, ErrInstitutionalAccess
	default:
		if resp.StatusCode >= 500 {
			return nil, true, fmt.Errorf("http %d", resp.StatusCode)
		}
		return nil, false, fmt.Errorf("http %d", resp.StatusCode)
	}

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, true, err
	}
	// Transcode GBK/GB2312 to UTF-8 if needed.
	ct := resp.Header.Get("Content-Type")
	body := transcodeIfNeeded(raw, ct)
	return body, false, nil
}

// transcodeIfNeeded converts GB2312/GBK encoded content to UTF-8.
func transcodeIfNeeded(body []byte, contentType string) []byte {
	charset := detectCharset(body, contentType)
	if charset == "" {
		return body
	}
	lower := strings.ToLower(charset)
	if !strings.Contains(lower, "gb2312") && !strings.Contains(lower, "gbk") && !strings.Contains(lower, "gb18030") {
		return body
	}
	reader := transform.NewReader(strings.NewReader(string(body)), simplifiedchinese.GBK.NewDecoder())
	out, err := io.ReadAll(reader)
	if err != nil {
		return body // return original on failure
	}
	return out
}

// detectCharset tries to find the charset from Content-Type header or HTML meta tag.
func detectCharset(body []byte, contentType string) string {
	if contentType != "" {
		for _, part := range strings.Split(contentType, ";") {
			part = strings.TrimSpace(part)
			if strings.HasPrefix(strings.ToLower(part), "charset=") {
				return strings.TrimPrefix(part, "charset=")
			}
		}
	}
	// Scan first 1024 bytes of body for meta charset.
	scan := string(body)
	if len(scan) > 1024 {
		scan = scan[:1024]
	}
	re := regexp.MustCompile(`(?i)charset=["']?([^"'\s;>]+)`)
	m := re.FindStringSubmatch(scan)
	if m != nil {
		return m[1]
	}
	return ""
}

// FetchVolumes fetches the volume list for a journal.
func (c *Client) FetchVolumes(ctx context.Context, j JournalSeed, filterYear int) ([]Volume, error) {
	volURL := j.BaseURL() + "/EN/volumn/volumn.shtml"
	body, err := c.fetch(ctx, volURL)
	if err != nil {
		// Try CN path if EN fails.
		volURL = j.BaseURL() + "/CN/volumn/volumn.shtml"
		body, err = c.fetch(ctx, volURL)
		if err != nil {
			return nil, err
		}
	}
	doc, err := html.Parse(strings.NewReader(string(body)))
	if err != nil {
		return nil, fmt.Errorf("parse volumes: %w", err)
	}
	return parseVolumeList(doc, j, filterYear), nil
}

// parseVolumeList extracts Volume entries from a CJOE volume list page.
func parseVolumeList(doc *html.Node, j JournalSeed, filterYear int) []Volume {
	var volumes []Volume
	yearRE := regexp.MustCompile(`\b(19|20)\d{2}\b`)
	volRE := regexp.MustCompile(`(?i)[Vv]ol[.\s]*(\d+)`)
	issueRE := regexp.MustCompile(`(?i)[Nn]o[.\s]*(\d+)`)

	var walk func(*html.Node)
	walk = func(n *html.Node) {
		if n.Type == html.ElementNode && n.Data == "a" {
			var href, text string
			for _, a := range n.Attr {
				if a.Key == "href" {
					href = a.Val
				}
			}
			text = strings.TrimSpace(nodeText(n))
			if href == "" || (!strings.Contains(href, "volumn") && !strings.Contains(href, "showJournalArticle")) {
				for c := n.FirstChild; c != nil; c = c.NextSibling {
					walk(c)
				}
				return
			}
			// Build absolute URL.
			if !strings.HasPrefix(href, "http") {
				base := j.BaseURL()
				if strings.HasPrefix(href, "/") {
					u, _ := url.Parse("https://" + j.Host)
					href = u.String() + href
				} else {
					href = base + "/" + href
				}
			}
			// Extract year.
			year := 0
			if m := yearRE.FindString(text); m != "" {
				year, _ = strconv.Atoi(m)
			}
			if year == 0 {
				if m := yearRE.FindString(href); m != "" {
					year, _ = strconv.Atoi(m)
				}
			}
			if filterYear > 0 && year != filterYear {
				for c := n.FirstChild; c != nil; c = c.NextSibling {
					walk(c)
				}
				return
			}
			// Extract volume.
			vol := 0
			if m := volRE.FindStringSubmatch(text); len(m) > 1 {
				vol, _ = strconv.Atoi(m[1])
			}
			// Extract issue.
			issue := 0
			if m := issueRE.FindStringSubmatch(text); len(m) > 1 {
				issue, _ = strconv.Atoi(m[1])
			}
			volumes = append(volumes, Volume{
				Journal: j.Slug,
				Year:    year,
				Volume:  vol,
				Issue:   issue,
				URL:     href,
			})
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(doc)
	return dedupeVolumes(volumes)
}

func dedupeVolumes(vs []Volume) []Volume {
	seen := map[string]bool{}
	var out []Volume
	for _, v := range vs {
		key := v.URL
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, v)
	}
	return out
}

// FetchIssueArticles fetches articles from one issue URL.
func (c *Client) FetchIssueArticles(ctx context.Context, j JournalSeed, vol Volume) ([]Article, error) {
	body, err := c.fetch(ctx, vol.URL)
	if err != nil {
		return nil, err
	}
	doc, err := html.Parse(strings.NewReader(string(body)))
	if err != nil {
		return nil, fmt.Errorf("parse articles: %w", err)
	}
	return parseArticleList(doc, j, vol), nil
}

// parseArticleList extracts Article records from an issue page.
func parseArticleList(doc *html.Node, j JournalSeed, vol Volume) []Article {
	var articles []Article
	doiRE := regexp.MustCompile(`10\.\d{4,9}/[^\s,<"]+`)
	pagesRE := regexp.MustCompile(`(\d+)\s*[–\-]\s*(\d+)`)

	// Walk looking for table rows or dl/dt patterns common in CJOE.
	var rows []*html.Node
	var collectRows func(*html.Node)
	collectRows = func(n *html.Node) {
		if n.Type == html.ElementNode && (n.Data == "tr" || n.Data == "li" || n.Data == "dt") {
			rows = append(rows, n)
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			collectRows(c)
		}
	}
	collectRows(doc)

	for _, row := range rows {
		text := strings.TrimSpace(nodeText(row))
		if text == "" || len(text) < 10 {
			continue
		}
		// Extract DOI from links or text.
		doi := ""
		var walk func(*html.Node)
		walk = func(n *html.Node) {
			if n.Type == html.ElementNode && n.Data == "a" {
				for _, a := range n.Attr {
					if a.Key == "href" && strings.Contains(a.Val, "doi.org") {
						m := doiRE.FindString(a.Val)
						if m != "" && doi == "" {
							doi = m
						}
					}
				}
			}
			for c := n.FirstChild; c != nil; c = c.NextSibling {
				walk(c)
			}
		}
		walk(row)
		if doi == "" {
			m := doiRE.FindString(text)
			if m != "" {
				doi = m
			}
		}

		// Heuristic: rows with a DOI or long title-like text are articles.
		if doi == "" && len(text) < 20 {
			continue
		}

		// Extract pages.
		pages := ""
		if m := pagesRE.FindStringSubmatch(text); len(m) > 2 {
			pages = m[1] + "-" + m[2]
		}

		// Find article title: first <a> text in the row.
		title := ""
		var findTitle func(*html.Node)
		findTitle = func(n *html.Node) {
			if title != "" {
				return
			}
			if n.Type == html.ElementNode && n.Data == "a" {
				t := strings.TrimSpace(nodeText(n))
				if len(t) > 10 {
					title = t
				}
			}
			for c := n.FirstChild; c != nil; c = c.NextSibling {
				findTitle(c)
			}
		}
		findTitle(row)
		if title == "" {
			continue
		}

		// Authors: text after title up to pages or DOI.
		authors := extractAuthors(text, title, doi, pages)

		artURL := ""
		if doi != "" {
			artURL = "https://doi.org/" + doi
		}

		articles = append(articles, Article{
			Journal: j.Slug,
			Year:    vol.Year,
			Volume:  vol.Volume,
			Issue:   vol.Issue,
			Title:   title,
			Authors: authors,
			Pages:   pages,
			DOI:     doi,
			URL:     artURL,
		})
	}
	return articles
}

// extractAuthors tries to pull author names from a row's text.
func extractAuthors(fullText, title, doi, pages string) string {
	// Remove title.
	s := strings.Replace(fullText, title, "", 1)
	// Remove DOI.
	if doi != "" {
		s = strings.Replace(s, doi, "", 1)
	}
	// Remove pages.
	if pages != "" {
		s = strings.Replace(s, pages, "", 1)
	}
	s = strings.TrimSpace(s)
	// Normalize Chinese comma separators.
	s = strings.ReplaceAll(s, "，", ", ")
	// Truncate if too long (likely not just author names).
	if len(s) > 200 {
		s = s[:200]
	}
	return strings.TrimSpace(s)
}

// FetchArticleDetail fetches full article detail from a DOI or detail URL.
func (c *Client) FetchArticleDetail(ctx context.Context, j JournalSeed, doi string) (*ArticleDetail, error) {
	rawURL := j.BaseURL() + "/EN/article/showArticleInf.do?doi=" + url.QueryEscape(doi)
	body, err := c.fetch(ctx, rawURL)
	if err != nil {
		// Try alternate URL.
		rawURL = "https://doi.org/" + doi
		body, err = c.fetch(ctx, rawURL)
		if err != nil {
			return nil, err
		}
	}
	doc, err := html.Parse(strings.NewReader(string(body)))
	if err != nil {
		return nil, fmt.Errorf("parse article detail: %w", err)
	}
	detail := &ArticleDetail{
		Article: Article{
			Journal: j.Slug,
			DOI:     doi,
			URL:     "https://doi.org/" + doi,
		},
	}
	detail.Title = findText(doc, "h1")
	if detail.Title == "" {
		detail.Title = findMetaName(doc, "citation_title")
	}
	detail.Abstract = extractAbstract(doc)
	detail.Keywords = extractKeywords(doc)
	return detail, nil
}

// extractAbstract finds the abstract text from common CJOE patterns.
func extractAbstract(doc *html.Node) string {
	// Try <div class="*abstract*"> or <p class="*abstract*">.
	var result string
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		if result != "" {
			return
		}
		if n.Type == html.ElementNode {
			for _, a := range n.Attr {
				if a.Key == "class" && strings.Contains(strings.ToLower(a.Val), "abstract") {
					result = strings.TrimSpace(nodeText(n))
					return
				}
				if a.Key == "id" && strings.Contains(strings.ToLower(a.Val), "abstract") {
					result = strings.TrimSpace(nodeText(n))
					return
				}
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(doc)
	return result
}

// extractKeywords finds keywords from CJOE article detail pages.
func extractKeywords(doc *html.Node) []string {
	text := nodeText(doc)
	// Look for "Keywords:" or "关键词:" patterns.
	re := regexp.MustCompile(`(?i)(?:Keywords?|关键词)[:\s]+([^\n]+)`)
	m := re.FindStringSubmatch(text)
	if m == nil {
		return nil
	}
	raw := strings.TrimSpace(m[1])
	// Split by semicolons, commas, or Chinese comma.
	raw = strings.ReplaceAll(raw, "；", ";")
	raw = strings.ReplaceAll(raw, "，", ",")
	var kws []string
	for _, kw := range strings.FieldsFunc(raw, func(r rune) bool { return r == ';' || r == ',' }) {
		kw = strings.TrimSpace(kw)
		if kw != "" {
			kws = append(kws, kw)
		}
	}
	return kws
}

// --- HTML helpers ---

func findText(n *html.Node, tagName string) string {
	var result string
	var walk func(*html.Node) bool
	walk = func(n *html.Node) bool {
		if n.Type == html.ElementNode && n.Data == tagName {
			result = strings.TrimSpace(nodeText(n))
			return true
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			if walk(c) {
				return true
			}
		}
		return false
	}
	walk(n)
	return result
}

func findMetaName(n *html.Node, name string) string {
	var result string
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		if n.Type == html.ElementNode && n.Data == "meta" {
			var isName, content bool
			var val string
			for _, a := range n.Attr {
				if a.Key == "name" && a.Val == name {
					isName = true
				}
				if a.Key == "content" {
					content = true
					val = a.Val
				}
			}
			if isName && content {
				result = val
				return
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(n)
	return result
}

func nodeText(n *html.Node) string {
	var b strings.Builder
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		if n.Type == html.TextNode {
			b.WriteString(n.Data)
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(n)
	return b.String()
}

// ScoreMatch computes relevance of query words against title and abstract.
// Exported for use in search command.
func ScoreMatch(words []string, title, abstract string) int {
	lt := strings.ToLower(title)
	la := strings.ToLower(abstract)
	score := 0
	for _, w := range words {
		if strings.Contains(lt, w) {
			score += 2
		}
		if la != "" && strings.Contains(la, w) {
			score++
		}
	}
	return score
}

