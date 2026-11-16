package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
)

const (
	exaDefaultResults = 5
	exaMaxResults     = 10
	exaMaxDomains     = 20
	// Highlights are the recommended extraction mode for agents; the explicit
	// budget keeps one result from flooding a small model's context.
	exaHighlightChars = 2000
	exaService        = "web_search"
)

type exa struct{ up *upstream }

func (e *exa) search(ctx context.Context, args map[string]string) (string, error) {
	query := strings.TrimSpace(args["query"])
	n := clamp(atoi(args["num_results"], exaDefaultResults), 1, exaMaxResults)

	body := map[string]any{
		"query":      query,
		"type":       "auto",
		"numResults": n,
		"contents":   map[string]any{"highlights": map[string]any{"maxCharacters": exaHighlightChars}},
	}
	if domains := splitList(args["include_domains"], exaMaxDomains); len(domains) > 0 {
		body["includeDomains"] = domains
	}
	payload, err := json.Marshal(body)
	if err != nil {
		return "", errf(CodeBadRequest, "could not encode the search request: %v", err)
	}

	resp, err := e.up.do(ctx, func(ctx context.Context) (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, e.up.base+"/search", bytes.NewReader(payload))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/json")
		return req, nil
	})
	if err != nil {
		return "", err
	}
	if resp.status != http.StatusOK {
		e.up.log.Warn("search rejected", "upstream", e.up.name, "status", resp.status, "detail", bodyMessage(resp.body))
		return "", statusError(exaService, resp.status, resp.body)
	}

	var parsed struct {
		Results []struct {
			Title         string   `json:"title"`
			URL           string   `json:"url"`
			PublishedDate string   `json:"publishedDate"`
			Author        string   `json:"author"`
			Highlights    []string `json:"highlights"`
			Text          string   `json:"text"`
		} `json:"results"`
	}
	if err := json.Unmarshal(resp.body, &parsed); err != nil {
		return "", errf(CodeUpstream, "the search service returned a response that could not be read")
	}
	if len(parsed.Results) == 0 {
		return fmt.Sprintf("No results for %q. Try different keywords or remove include_domains.", query), nil
	}

	var b strings.Builder
	fmt.Fprintf(&b, "Search results for %q:\n", query)
	for i, r := range parsed.Results {
		title := strings.TrimSpace(r.Title)
		if title == "" {
			title = r.URL
		}
		fmt.Fprintf(&b, "\n%d. %s\n   URL: %s\n", i+1, title, r.URL)
		if d := datePart(r.PublishedDate); d != "" {
			fmt.Fprintf(&b, "   Published: %s\n", d)
		}
		excerpts := r.Highlights
		if len(excerpts) == 0 && strings.TrimSpace(r.Text) != "" {
			excerpts = []string{r.Text}
		}
		for _, h := range excerpts {
			if h = clip(h, exaHighlightChars); h != "" {
				fmt.Fprintf(&b, "   - %s\n", h)
			}
		}
	}
	return b.String(), nil
}

// datePart keeps the YYYY-MM-DD part of an ISO timestamp.
func datePart(s string) string {
	if len(s) >= 10 {
		return s[:10]
	}
	return s
}

func atoi(s string, def int) int {
	if n, err := strconv.Atoi(strings.TrimSpace(s)); err == nil {
		return n
	}
	return def
}

func clamp(n, lo, hi int) int {
	return max(lo, min(n, hi))
}

func splitList(s string, limit int) []string {
	var out []string
	for _, part := range strings.Split(s, ",") {
		if p := strings.TrimSpace(part); p != "" {
			out = append(out, p)
			if len(out) == limit {
				break
			}
		}
	}
	return out
}
