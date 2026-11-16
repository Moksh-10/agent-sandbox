package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
)

const (
	docsService       = "documentation lookup"
	maxLibraryMatch   = 5
	maxInfoSnippets   = 6
	maxCodeSnippets   = 8
	maxCodePerSnippet = 3
)

type context7 struct{ up *upstream }

// resolve maps a library name to documentation ids.
func (c *context7) resolve(ctx context.Context, args map[string]string) (string, error) {
	name := strings.TrimSpace(args["libraryName"])
	query := strings.TrimSpace(args["query"])

	resp, err := c.up.do(ctx, func(ctx context.Context) (*http.Request, error) {
		q := url.Values{"libraryName": {name}, "query": {query}}
		return http.NewRequestWithContext(ctx, http.MethodGet, c.up.base+"/api/v2/libs/search?"+q.Encode(), nil)
	})
	if err != nil {
		return "", err
	}
	if resp.status != http.StatusOK {
		c.up.log.Warn("library search rejected", "upstream", c.up.name, "status", resp.status, "detail", bodyMessage(resp.body))
		return "", statusError(docsService, resp.status, resp.body)
	}

	var parsed struct {
		Results []struct {
			ID          string `json:"id"`
			Title       string `json:"title"`
			Description string `json:"description"`
		} `json:"results"`
	}
	if err := json.Unmarshal(resp.body, &parsed); err != nil {
		return "", errf(CodeUpstream, "the documentation service returned a response that could not be read")
	}
	if len(parsed.Results) == 0 {
		return fmt.Sprintf("No documentation found for %q. Check the spelling or try a broader name.", name), nil
	}

	var b strings.Builder
	fmt.Fprintf(&b, "Libraries matching %q (pass an id to query_docs):\n", name)
	for i, r := range parsed.Results {
		if i == maxLibraryMatch {
			break
		}
		fmt.Fprintf(&b, "- %s: %s", r.ID, strings.TrimSpace(r.Title))
		if d := clip(r.Description, 200); d != "" {
			fmt.Fprintf(&b, " - %s", d)
		}
		b.WriteByte('\n')
	}
	return b.String(), nil
}

// docs fetches documentation snippets for one library and question.
func (c *context7) docs(ctx context.Context, args map[string]string) (string, error) {
	id := strings.TrimSpace(args["libraryId"])
	query := strings.TrimSpace(args["query"])
	if !validLibraryID(id) {
		return "", errf(CodeBadRequest, "libraryId %q is not valid; it must be an id returned by resolve_library_id, shaped like /org/project. Call resolve_library_id first.", id)
	}

	resp, err := c.up.do(ctx, func(ctx context.Context) (*http.Request, error) {
		q := url.Values{"libraryId": {id}, "query": {query}, "type": {"json"}}
		return http.NewRequestWithContext(ctx, http.MethodGet, c.up.base+"/api/v2/context?"+q.Encode(), nil)
	})
	if err != nil {
		return "", err
	}

	switch resp.status {
	case http.StatusOK:
	case http.StatusMovedPermanently:
		return "", errf(CodeNotFound, "this library has moved%s. Call resolve_library_id again to get its current id.", redirectHint(resp))
	case http.StatusNotFound:
		return "", errf(CodeNotFound, "no documentation exists for %q. Call resolve_library_id to find a valid id.", id)
	case http.StatusUnprocessableEntity:
		return "", errf(CodeBadRequest, "documentation for %q is unavailable (the library is too large or has no code). Try a different library.", id)
	default:
		c.up.log.Warn("documentation lookup rejected", "upstream", c.up.name, "status", resp.status, "detail", bodyMessage(resp.body))
		return "", statusError(docsService, resp.status, resp.body)
	}
	return renderDocs(resp.body, id), nil
}

// redirectHint extracts a moved-to location from a 301 response, if present.
func redirectHint(resp response) string {
	var p struct {
		RedirectURL string `json:"redirectUrl"`
	}
	if json.Unmarshal(resp.body, &p) == nil && p.RedirectURL != "" {
		return " (now " + clip(p.RedirectURL, 120) + ")"
	}
	if loc := resp.header.Get("Location"); loc != "" {
		return " (now " + clip(loc, 120) + ")"
	}
	return ""
}

// renderDocs turns the JSON response into compact text. If the service answers
// with plain text instead (or an unexpected shape), that text is passed through.
func renderDocs(body []byte, id string) string {
	var p struct {
		CodeSnippets []struct {
			CodeTitle       string `json:"codeTitle"`
			CodeDescription string `json:"codeDescription"`
			PageTitle       string `json:"pageTitle"`
			CodeList        []struct {
				Language string `json:"language"`
				Code     string `json:"code"`
			} `json:"codeList"`
		} `json:"codeSnippets"`
		InfoSnippets []struct {
			Breadcrumb string `json:"breadcrumb"`
			Content    string `json:"content"`
		} `json:"infoSnippets"`
	}
	if err := json.Unmarshal(body, &p); err != nil {
		if text := strings.TrimSpace(string(body)); text != "" {
			return text
		}
		return "No documentation returned for " + id + "."
	}
	if len(p.CodeSnippets) == 0 && len(p.InfoSnippets) == 0 {
		return "No documentation matched that question for " + id + ". Try rephrasing it more specifically."
	}

	var b strings.Builder
	fmt.Fprintf(&b, "Documentation for %s:\n", id)
	for i, s := range p.InfoSnippets {
		if i == maxInfoSnippets {
			break
		}
		if s.Breadcrumb != "" {
			fmt.Fprintf(&b, "\n## %s\n", strings.TrimSpace(s.Breadcrumb))
		} else {
			b.WriteString("\n")
		}
		b.WriteString(strings.TrimSpace(s.Content) + "\n")
	}
	for i, s := range p.CodeSnippets {
		if i == maxCodeSnippets {
			break
		}
		title := strings.TrimSpace(s.CodeTitle)
		if title == "" {
			title = strings.TrimSpace(s.PageTitle)
		}
		fmt.Fprintf(&b, "\n### %s\n", title)
		if d := strings.TrimSpace(s.CodeDescription); d != "" {
			b.WriteString(d + "\n")
		}
		for j, c := range s.CodeList {
			if j == maxCodePerSnippet {
				break
			}
			fmt.Fprintf(&b, "```%s\n%s\n```\n", c.Language, strings.TrimSpace(c.Code))
		}
	}
	return b.String()
}

// validLibraryID accepts /org/project and /org/project/version.
func validLibraryID(id string) bool {
	if !strings.HasPrefix(id, "/") || strings.ContainsAny(id, " \t\n?#") {
		return false
	}
	parts := strings.Split(strings.TrimPrefix(id, "/"), "/")
	if len(parts) < 2 || len(parts) > 3 {
		return false
	}
	for _, p := range parts {
		if p == "" {
			return false
		}
	}
	return true
}
