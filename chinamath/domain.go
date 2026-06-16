// Package chinamath provides the kit Domain for chinamath-cli (binary: cmath).
package chinamath

import (
	"context"
	"errors"
	"strings"

	"github.com/tamnd/any-cli/kit"
	"github.com/tamnd/any-cli/kit/errs"
)

func init() { kit.Register(Domain{}) }

// Domain is the CJOE Chinese math journals driver.
type Domain struct{}

// Info describes the scheme, hostnames, and binary identity.
func (Domain) Info() kit.DomainInfo {
	return kit.DomainInfo{
		Scheme:  "chinamath",
		Aliases: []string{"cmath"},
		Hosts: []string{
			"actamath.cjoe.ac.cn",
			"applmath.cjoe.ac.cn",
			"computmath.cjoe.ac.cn",
			"sysmath.cjoe.ac.cn",
		},
		Identity: kit.Identity{
			Binary: "cmath",
			Short:  "Browse Chinese academic math journals on CJOE",
			Long: `cmath reads Chinese academic math journals hosted on the CJOE platform.

It fetches article metadata (title, authors, DOI, abstract, keywords)
from open-access journal pages on *.cjoe.ac.cn over HTTPS. No account
required; full-text PDFs require an institutional subscription.

Quick start:
  cmath journals                          list all 8 supported journals
  cmath volumes sxxb_en                   list volumes for Acta Mathematica Sinica (EN)
  cmath volumes sxxb_en --year 2023       volumes for 2023
  cmath articles sxxb_en --year 2023      articles from 2023
  cmath article sxxb_en 10.1007/s10114-024-2316-x   article detail
  cmath search sxxb_en "stability"        keyword search`,
			Site: "cjoe.ac.cn",
			Repo: "https://github.com/tamnd/chinamath-cli",
		},
	}
}

// Register installs operations onto app.
func (Domain) Register(app *kit.App) {
	app.SetClient(newClient)

	kit.Handle(app, kit.OpMeta{
		Name:    "journals",
		Group:   "discover",
		Summary: "List all supported CJOE math journals",
	}, listJournals)

	kit.Handle(app, kit.OpMeta{
		Name:    "volumes",
		Group:   "browse",
		Summary: "List volumes/issues for a journal",
		Args:    []kit.Arg{{Name: "slug", Help: "journal slug (e.g. sxxb_en, jcm, jssc)"}},
	}, listVolumes)

	kit.Handle(app, kit.OpMeta{
		Name:    "articles",
		Group:   "browse",
		Summary: "List articles for a journal, optionally filtered by year/volume",
		Args:    []kit.Arg{{Name: "slug", Help: "journal slug"}},
	}, listArticles)

	kit.Handle(app, kit.OpMeta{
		Name:    "article",
		Group:   "browse",
		Summary: "Fetch article detail by DOI",
		Single:  true,
		Args: []kit.Arg{
			{Name: "slug", Help: "journal slug"},
			{Name: "doi", Help: "article DOI, e.g. 10.1007/s10114-024-2316-x"},
		},
	}, getArticle)

	kit.Handle(app, kit.OpMeta{
		Name:    "search",
		Group:   "discover",
		Summary: "Search article titles and abstracts by keyword",
		Args: []kit.Arg{
			{Name: "slug", Help: "journal slug"},
			{Name: "query", Help: "search query"},
		},
	}, searchArticles)
}

func newClient(_ context.Context, cfg kit.Config) (any, error) {
	delay := DefaultDelay
	if cfg.Rate > 0 {
		delay = cfg.Rate
	}
	timeout := DefaultTimeout
	if cfg.Timeout > 0 {
		timeout = cfg.Timeout
	}
	return NewClient(delay, timeout), nil
}

// --- input types ---

type journalsIn struct {
	Client *Client `kit:"inject"`
}

type volumesIn struct {
	Slug   string  `kit:"arg" help:"journal slug"`
	Year   int     `kit:"flag" help:"filter by year"`
	Client *Client `kit:"inject"`
}

type articlesIn struct {
	Slug   string  `kit:"arg" help:"journal slug"`
	Year   int     `kit:"flag" help:"filter by year"`
	Volume int     `kit:"flag" name:"volume" help:"filter by volume number"`
	Limit  int     `kit:"flag,inherit" help:"max articles to return"`
	Client *Client `kit:"inject"`
}

type articleIn struct {
	Slug   string  `kit:"arg" help:"journal slug"`
	DOI    string  `kit:"arg" help:"article DOI"`
	Client *Client `kit:"inject"`
}

type searchIn struct {
	Slug   string  `kit:"arg" help:"journal slug"`
	Query  string  `kit:"arg" help:"search query"`
	Year   int     `kit:"flag" help:"restrict to year"`
	Limit  int     `kit:"flag,inherit" help:"max results to return"`
	Client *Client `kit:"inject"`
}

// --- handlers ---

func listJournals(_ context.Context, _ journalsIn, emit func(*Journal) error) error {
	for _, j := range AllJournals() {
		jCopy := j
		if err := emit(&jCopy); err != nil {
			return err
		}
	}
	return nil
}

func listVolumes(ctx context.Context, in volumesIn, emit func(*Volume) error) error {
	if in.Slug == "" {
		return errs.Usage("slug is required")
	}
	j, ok := FindJournal(in.Slug)
	if !ok {
		return errs.NotFound("unknown journal slug %q -- run 'cmath journals' to list available slugs", in.Slug)
	}
	volumes, err := in.Client.FetchVolumes(ctx, j, in.Year)
	if err != nil {
		return mapErr(err)
	}
	for i := range volumes {
		if err := emit(&volumes[i]); err != nil {
			return err
		}
	}
	return nil
}

func listArticles(ctx context.Context, in articlesIn, emit func(*Article) error) error {
	if in.Slug == "" {
		return errs.Usage("slug is required")
	}
	j, ok := FindJournal(in.Slug)
	if !ok {
		return errs.NotFound("unknown journal slug %q", in.Slug)
	}
	limit := in.Limit
	if limit <= 0 {
		limit = 20
	}

	volumes, err := in.Client.FetchVolumes(ctx, j, in.Year)
	if err != nil {
		return mapErr(err)
	}
	// Filter by volume number if requested.
	if in.Volume > 0 {
		var filtered []Volume
		for _, v := range volumes {
			if v.Volume == in.Volume {
				filtered = append(filtered, v)
			}
		}
		volumes = filtered
	}

	count := 0
	for _, vol := range volumes {
		if count >= limit {
			break
		}
		arts, err := in.Client.FetchIssueArticles(ctx, j, vol)
		if err != nil {
			continue
		}
		for i := range arts {
			if count >= limit {
				break
			}
			if err := emit(&arts[i]); err != nil {
				return err
			}
			count++
		}
	}
	return nil
}

func getArticle(ctx context.Context, in articleIn, emit func(*ArticleDetail) error) error {
	if in.Slug == "" {
		return errs.Usage("slug is required")
	}
	if in.DOI == "" {
		return errs.Usage("doi is required")
	}
	j, ok := FindJournal(in.Slug)
	if !ok {
		return errs.NotFound("unknown journal slug %q", in.Slug)
	}
	detail, err := in.Client.FetchArticleDetail(ctx, j, in.DOI)
	if err != nil {
		return mapErr(err)
	}
	return emit(detail)
}

func searchArticles(ctx context.Context, in searchIn, emit func(*Article) error) error {
	if in.Slug == "" {
		return errs.Usage("slug is required")
	}
	if in.Query == "" {
		return errs.Usage("query is required")
	}
	j, ok := FindJournal(in.Slug)
	if !ok {
		return errs.NotFound("unknown journal slug %q", in.Slug)
	}
	limit := in.Limit
	if limit <= 0 {
		limit = 20
	}
	words := strings.Fields(strings.ToLower(in.Query))

	volumes, err := in.Client.FetchVolumes(ctx, j, in.Year)
	if err != nil {
		return mapErr(err)
	}
	// Limit to last 2 years by default.
	if in.Year == 0 && len(volumes) > 8 {
		volumes = volumes[:8]
	}

	type scored struct {
		art   Article
		score int
	}
	var results []scored
	for _, vol := range volumes {
		arts, err := in.Client.FetchIssueArticles(ctx, j, vol)
		if err != nil {
			continue
		}
		for _, art := range arts {
			s := ScoreMatch(words, art.Title, "")
			if s > 0 {
				results = append(results, scored{art, s})
			}
		}
	}
	// Sort by score descending.
	for i := 1; i < len(results); i++ {
		for k := i; k > 0 && results[k].score > results[k-1].score; k-- {
			results[k], results[k-1] = results[k-1], results[k]
		}
	}

	count := 0
	for _, r := range results {
		if count >= limit {
			break
		}
		artCopy := r.art
		if err := emit(&artCopy); err != nil {
			return err
		}
		count++
	}
	return nil
}

// mapErr converts library errors to kit error kinds.
func mapErr(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, ErrNotFound) {
		return errs.NotFound("%s", err.Error())
	}
	if errors.Is(err, ErrInstitutionalAccess) {
		return errs.NeedAuth("%s", err.Error())
	}
	return err
}
