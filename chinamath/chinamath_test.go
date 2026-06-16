package chinamath

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"golang.org/x/net/html"
)

func newTestClient() *Client {
	return NewClient(0, 5*time.Second)
}

func TestJournals_staticList(t *testing.T) {
	journals := AllJournals()
	if len(journals) != 8 {
		t.Errorf("expected 8 journals, got %d", len(journals))
	}
	if journals[0].Slug != "sxxb_cn" {
		t.Errorf("first slug = %q, want sxxb_cn", journals[0].Slug)
	}
}

func TestFindJournal_found(t *testing.T) {
	j, ok := FindJournal("sxxb_en")
	if !ok {
		t.Fatal("expected to find sxxb_en")
	}
	if j.Name != "Acta Mathematica Sinica, English Series" {
		t.Errorf("Name = %q", j.Name)
	}
	if j.ISSN != "1439-8516" {
		t.Errorf("ISSN = %q, want 1439-8516", j.ISSN)
	}
}

func TestFindJournal_notFound(t *testing.T) {
	_, ok := FindJournal("no-such-journal")
	if ok {
		t.Error("expected not found")
	}
}

func TestJournalSeed_baseURL_patternA(t *testing.T) {
	j := JournalSeed{Slug: "sxxb_en", PathPrefix: "Jwk_", Host: "actamath.cjoe.ac.cn"}
	want := "https://actamath.cjoe.ac.cn/Jwk_sxxb_en"
	if got := j.BaseURL(); got != want {
		t.Errorf("BaseURL() = %q, want %q", got, want)
	}
}

func TestJournalSeed_baseURL_patternB(t *testing.T) {
	j := JournalSeed{Slug: "jcm", PathPrefix: "", Host: "computmath.cjoe.ac.cn"}
	want := "https://computmath.cjoe.ac.cn/jcm"
	if got := j.BaseURL(); got != want {
		t.Errorf("BaseURL() = %q, want %q", got, want)
	}
}

func TestCjoeReferer_patternA(t *testing.T) {
	rawURL := "https://actamath.cjoe.ac.cn/Jwk_sxxb_en/EN/volumn/volumn.shtml"
	got := cjoeReferer(rawURL)
	want := "https://actamath.cjoe.ac.cn/"
	if got != want {
		t.Errorf("cjoeReferer = %q, want %q", got, want)
	}
}

func TestCjoeReferer_patternB(t *testing.T) {
	rawURL := "https://computmath.cjoe.ac.cn/jcm/EN/volumn/volumn.shtml"
	got := cjoeReferer(rawURL)
	want := "https://computmath.cjoe.ac.cn/jcm/"
	if got != want {
		t.Errorf("cjoeReferer = %q, want %q", got, want)
	}
}

func TestGet_sendsRequiredHeaders(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("User-Agent") == "" {
			t.Error("no User-Agent header")
		}
		if r.Header.Get("Referer") == "" {
			t.Error("no Referer header")
		}
		if r.Header.Get("Accept-Language") == "" {
			t.Error("no Accept-Language header")
		}
		_, _ = w.Write([]byte("ok"))
	}))
	defer srv.Close()

	c := newTestClient()
	body, err := c.fetch(context.Background(), srv.URL+"/Jwk_test/EN/volumn/volumn.shtml")
	if err != nil {
		t.Fatal(err)
	}
	if string(body) != "ok" {
		t.Errorf("body = %q, want ok", body)
	}
}

func TestGet_404returnsErrNotFound(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	c := newTestClient()
	_, err := c.fetch(context.Background(), srv.URL)
	if err == nil || !strings.Contains(err.Error(), "not found") {
		t.Errorf("err = %v, want ErrNotFound", err)
	}
}

func TestGet_retryOn5xx(t *testing.T) {
	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		if hits < 2 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte("recovered"))
	}))
	defer srv.Close()

	c := newTestClient()
	c.retries = 3
	body, err := c.fetch(context.Background(), srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	if string(body) != "recovered" {
		t.Errorf("body = %q", body)
	}
}

func TestDetectCharset_fromContentType(t *testing.T) {
	cases := []struct {
		ct   string
		want string
	}{
		{"text/html; charset=GB2312", "GB2312"},
		{"text/html; charset=UTF-8", "UTF-8"},
		{"text/html", ""},
	}
	for _, tc := range cases {
		got := detectCharset(nil, tc.ct)
		if got != tc.want {
			t.Errorf("detectCharset(%q) = %q, want %q", tc.ct, got, tc.want)
		}
	}
}

func TestDetectCharset_fromHTML(t *testing.T) {
	body := `<html><head><meta charset="GBK"></head><body></body></html>`
	got := detectCharset([]byte(body), "text/html")
	if !strings.Contains(strings.ToUpper(got), "GBK") {
		t.Errorf("detectCharset from HTML = %q, want GBK", got)
	}
}

func TestScoreMatch(t *testing.T) {
	words := []string{"stability", "differential"}
	score := ScoreMatch(words, "Stability of Differential Equations", "")
	if score < 4 {
		t.Errorf("score = %d, expected >= 4 for both words in title", score)
	}
	score2 := ScoreMatch(words, "Random Title", "stability and differential equations")
	if score2 < 2 {
		t.Errorf("abstract-only score = %d, expected >= 2", score2)
	}
}

func TestExtractKeywords_semicolonSep(t *testing.T) {
	body := `<html><body><p>Keywords: stability; differential equations; convergence</p></body></html>`
	doc, _ := html.Parse(strings.NewReader(body))
	kws := extractKeywords(doc)
	if len(kws) < 3 {
		t.Errorf("expected 3 keywords, got %d: %v", len(kws), kws)
	}
}

func TestExtractKeywords_commaSep(t *testing.T) {
	body := `<html><body><p>Keywords: matrix, eigenvalue, convergence</p></body></html>`
	doc, _ := html.Parse(strings.NewReader(body))
	kws := extractKeywords(doc)
	if len(kws) < 3 {
		t.Errorf("expected 3 keywords, got %d: %v", len(kws), kws)
	}
}

func TestAllJournals_hasLanguage(t *testing.T) {
	journals := AllJournals()
	for _, j := range journals {
		if j.Language == "" {
			t.Errorf("journal %s has empty language", j.Slug)
		}
		if j.BaseURL == "" {
			t.Errorf("journal %s has empty base URL", j.Slug)
		}
	}
}

func TestDomainInfo(t *testing.T) {
	info := Domain{}.Info()
	if info.Scheme != "chinamath" {
		t.Errorf("Scheme = %q, want chinamath", info.Scheme)
	}
	if info.Identity.Binary != "cmath" {
		t.Errorf("Binary = %q, want cmath", info.Identity.Binary)
	}
	if len(info.Hosts) < 4 {
		t.Errorf("expected 4 CJOE hosts, got %d", len(info.Hosts))
	}
}
