package command

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/Kaidstor/yk-kai/internal/config"
	"github.com/Kaidstor/yk-kai/internal/exit"
	"github.com/Kaidstor/yk-kai/internal/gitlab"
	"github.com/Kaidstor/yk-kai/internal/output"
	"github.com/Kaidstor/yk-kai/internal/youtrack"
)

type issueGetter interface {
	Get(ctx context.Context, id string, full bool) (*youtrack.Issue, error)
}

type gitlabFactory func(host string) (gitlab.API, error)

type briefOptions struct {
	noGitLab   bool
	gitlabHost string
}

// BriefData — машиночитаемая сводка задачи для `yk-kai brief`.
type BriefData struct {
	ID              string            `json:"id"`
	IDReadable      string            `json:"idReadable"`
	URL             string            `json:"url"`
	Summary         string            `json:"summary"`
	Fields          map[string]string `json:"fields"`
	Repositories    []string          `json:"repositories"`
	MergeRequests   []BriefMR         `json:"mergeRequests"`
	Links           BriefLinks        `json:"links"`
	OpenItems       []OpenItem        `json:"openItems"`
	Sources         BriefSources      `json:"sources"`
	GitLabTruncated bool              `json:"gitlabTruncated,omitempty"`
}

// BriefSources — статус источников данных сводки.
type BriefSources struct {
	YouTrack string `json:"youtrack"`
	GitLab   string `json:"gitlab"`
}

// BriefMR — MR из GitLab или сырая ссылка из текста задачи.
type BriefMR struct {
	Project             string `json:"project"`
	IID                 int    `json:"iid"`
	Title               string `json:"title,omitempty"`
	State               string `json:"state,omitempty"`
	Draft               bool   `json:"draft"`
	TargetBranch        string `json:"target_branch,omitempty"`
	SourceBranch        string `json:"source_branch,omitempty"`
	DetailedMergeStatus string `json:"detailed_merge_status,omitempty"`
	HasConflicts        bool   `json:"has_conflicts"`
	PipelineStatus      string `json:"pipeline_status,omitempty"`
	UnresolvedThreads   *int   `json:"unresolved_threads,omitempty"`
	WebURL              string `json:"web_url"`
	FoundVia            string `json:"found_via"`
	Error               string `json:"error,omitempty"`
}

// BriefLink — классифицированная связь YouTrack.
type BriefLink struct {
	Relation   string `json:"relation"`
	IDReadable string `json:"idReadable"`
	Summary    string `json:"summary"`
	State      string `json:"state,omitempty"`
	Open       bool   `json:"open"`
}

// BriefLinks — открытые и закрытые связи задачи.
type BriefLinks struct {
	Open    []BriefLink `json:"open"`
	Closed  []BriefLink `json:"closed"`
	Unknown []BriefLink `json:"unknown,omitempty"`
}

// OpenItem — детерминированный пункт из списка «осталось сделать».
type OpenItem struct {
	Kind    string `json:"kind"`
	Ref     string `json:"ref,omitempty"`
	Summary string `json:"summary"`
	Details string `json:"details,omitempty"`
}

type mrLink struct {
	Host    string
	Project string
	IID     int
	WebURL  string
}

type checkboxItem struct {
	Source string
	Text   string
}

func cmdBrief(ctx context.Context, p *output.Printer, args []string) int {
	fs := flag.NewFlagSet("brief", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	noGitLab := fs.Bool("no-gitlab", false, "не обращаться к GitLab")
	gitlabHost := fs.String("gitlab-host", "", "хост GitLab")
	positional, err := parseArgs(fs, args)
	if err != nil {
		return p.Fail("brief", exit.Tool, "usage", "%s", err)
	}
	if len(positional) == 0 {
		return p.Fail("brief", exit.Tool, "usage",
			"нужен id задачи: yk-kai brief PROJ-123 [--no-gitlab] [--gitlab-host <host>]")
	}

	c, cfg, _, err := client()
	if err != nil {
		return p.Fail("brief", exit.Tool, "auth", "%s", err)
	}

	return runBrief(ctx, p, positional[0], cfg, c, briefOptions{
		noGitLab:   *noGitLab,
		gitlabHost: *gitlabHost,
	}, func(host string) (gitlab.API, error) {
		return gitlab.New(host)
	})
}

func runBrief(
	ctx context.Context,
	p *output.Printer,
	id string,
	cfg config.Config,
	yt issueGetter,
	opts briefOptions,
	newGitLab gitlabFactory,
) int {
	issue, err := yt.Get(ctx, id, true)
	if err != nil {
		return fail(p, "brief", err)
	}

	issueID := issue.IDReadable
	if issueID == "" {
		issueID = id
	}

	allLinks := extractIssueMRLinks(issue)
	if strings.TrimSpace(opts.gitlabHost) != "" && config.NormalizeHost(opts.gitlabHost) == "" {
		return p.Fail("brief", exit.Tool, "usage", "некорректный --gitlab-host: %q", opts.gitlabHost)
	}
	host := config.NormalizeHost(opts.gitlabHost)
	if host == "" {
		host = config.NormalizeHost(cfg.GitLabHost)
	}

	var textLinks []mrLink
	if host != "" {
		textLinks = filterMRLinksByHost(allLinks, host)
	} else {
		// Хост из текста задачи не принимаем автоматически: без явной настройки
		// возвращаем все сырые ссылки и не ходим в произвольный домен.
		textLinks = allLinks
	}

	checkboxes := extractIssueCheckboxes(issue)
	mrs, gitlabStatus, truncated, err := resolveGitLabMRs(ctx, p, issueID, host, opts.noGitLab, textLinks, newGitLab)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return p.Fail("brief", exit.Timeout, youtrack.KindTimeout, "%s", err)
		}
		return p.Fail("brief", exit.Tool, "canceled", "%s", err)
	}
	repos := collectRepositories(mrs)
	links := classifyLinks(issue.Links)
	openItems := buildOpenItems(links, mrs, checkboxes)

	data := BriefData{
		ID:              issueID,
		IDReadable:      issueID,
		URL:             cfg.IssueURL(issueID),
		Summary:         issue.Summary,
		Fields:          fieldMap(issue),
		Repositories:    repos,
		MergeRequests:   mrs,
		Links:           links,
		OpenItems:       openItems,
		Sources:         BriefSources{YouTrack: "ok", GitLab: gitlabStatus},
		GitLabTruncated: truncated,
	}

	return p.Result("brief", exit.OK, data, func(w io.Writer) {
		printBrief(w, data)
	})
}

func resolveGitLabMRs(
	ctx context.Context,
	p *output.Printer,
	issueID, host string,
	noGitLab bool,
	textLinks []mrLink,
	newGitLab gitlabFactory,
) ([]BriefMR, string, bool, error) {
	if noGitLab {
		p.Warn("GitLab пропущен (--no-gitlab)")
		return rawTextMRs(textLinks), "skipped", false, nil
	}
	if host == "" {
		p.Warn("gitlab_host не задан (config.json, YOUTRACK_GITLAB_HOST или --gitlab-host) — показаны только данные YouTrack")
		return rawTextMRs(textLinks), "skipped", false, nil
	}
	if ctx.Err() != nil {
		return nil, "", false, ctx.Err()
	}

	gl, err := newGitLab(host)
	if err != nil {
		p.Warn("GitLab недоступен (%s) — показаны только данные YouTrack", err)
		return rawTextMRs(textLinks), "unavailable", false, nil
	}

	searchMRs, truncated, err := gl.SearchMergeRequests(ctx, issueID)
	if err != nil {
		if ctx.Err() != nil {
			return nil, "", false, ctx.Err()
		}
		p.Warn("GitLab недоступен (%s) — показаны только данные YouTrack", err)
		return rawTextMRs(textLinks), "unavailable", false, nil
	}
	if truncated {
		p.Warn("поиск MR в GitLab вернул лимит 50 — часть MR могла не попасть в сводку")
	}

	byKey := make(map[string]*BriefMR, len(searchMRs)+len(textLinks))
	for _, mr := range searchMRs {
		item := briefMRFromGitLab(mr, "search")
		byKey[mrKey(item.Project, item.IID)] = &item
	}

	for _, link := range textLinks {
		if ctx.Err() != nil {
			return nil, "", false, ctx.Err()
		}
		key := mrKey(link.Project, link.IID)
		if existing, ok := byKey[key]; ok {
			existing.FoundVia = "both"
			continue
		}
		fetched, err := gl.GetMergeRequest(ctx, link.Project, link.IID)
		if err != nil {
			if ctx.Err() != nil {
				return nil, "", false, ctx.Err()
			}
			item := BriefMR{
				Project:  link.Project,
				IID:      link.IID,
				WebURL:   link.WebURL,
				FoundVia: "text",
				Error:    err.Error(),
			}
			byKey[key] = &item
			continue
		}
		item := briefMRFromGitLab(fetched, "text")
		if item.WebURL == "" {
			item.WebURL = link.WebURL
		}
		byKey[key] = &item
	}

	mrs := make([]BriefMR, 0, len(byKey))
	for _, mr := range byKey {
		if ctx.Err() != nil {
			return nil, "", false, ctx.Err()
		}
		if mr.State == "opened" && mr.Error == "" {
			// Гоча GitLab REST API: списочный поиск `GET /merge_requests` не
			// отдаёт head_pipeline, поэтому для открытых MR добираем детали.
			if mr.FoundVia != "text" && (mr.PipelineStatus == "" || mr.DetailedMergeStatus == "") {
				full, err := gl.GetMergeRequest(ctx, mr.Project, mr.IID)
				if err != nil {
					if ctx.Err() != nil {
						return nil, "", false, ctx.Err()
					}
				} else {
					mergeDetailedMR(mr, full)
				}
			}
			if mr.State == "opened" {
				count, discTruncated, err := gl.UnresolvedDiscussionsCount(ctx, mr.Project, mr.IID)
				if err != nil {
					if ctx.Err() != nil {
						return nil, "", false, ctx.Err()
					}
					p.Warn("не удалось получить обсуждения для %s!%d: %s", mr.Project, mr.IID, err)
				} else {
					c := count
					mr.UnresolvedThreads = &c
					if discTruncated {
						p.Warn("обсуждения %s!%d достигли лимита страниц — число unresolved_threads может быть неполным",
							mr.Project, mr.IID)
					}
				}
			}
		}
		mrs = append(mrs, *mr)
	}

	sortBriefMRs(mrs)
	return mrs, "ok", truncated, nil
}

func mergeDetailedMR(dst *BriefMR, full gitlab.MergeRequest) {
	if full.Title != "" {
		dst.Title = full.Title
	}
	if full.State != "" {
		dst.State = full.State
	}
	dst.Draft = full.Draft
	if full.TargetBranch != "" {
		dst.TargetBranch = full.TargetBranch
	}
	if full.SourceBranch != "" {
		dst.SourceBranch = full.SourceBranch
	}
	if full.DetailedMergeStatus != "" {
		dst.DetailedMergeStatus = full.DetailedMergeStatus
	}
	dst.HasConflicts = full.HasConflicts
	if full.PipelineStatus != "" {
		dst.PipelineStatus = full.PipelineStatus
	}
	if full.WebURL != "" {
		dst.WebURL = full.WebURL
	}
}

func briefMRFromGitLab(mr gitlab.MergeRequest, foundVia string) BriefMR {
	return BriefMR{
		Project:             mr.Project,
		IID:                 mr.IID,
		Title:               mr.Title,
		State:               mr.State,
		Draft:               mr.Draft,
		TargetBranch:        mr.TargetBranch,
		SourceBranch:        mr.SourceBranch,
		DetailedMergeStatus: mr.DetailedMergeStatus,
		HasConflicts:        mr.HasConflicts,
		PipelineStatus:      mr.PipelineStatus,
		WebURL:              mr.WebURL,
		FoundVia:            foundVia,
	}
}

func rawTextMRs(links []mrLink) []BriefMR {
	mrs := make([]BriefMR, 0, len(links))
	for _, link := range links {
		mrs = append(mrs, BriefMR{
			Project:  link.Project,
			IID:      link.IID,
			WebURL:   link.WebURL,
			FoundVia: "text",
		})
	}
	sortBriefMRs(mrs)
	return mrs
}

func sortBriefMRs(mrs []BriefMR) {
	stateRank := func(s string) int {
		switch s {
		case "opened":
			return 0
		case "merged":
			return 1
		case "closed":
			return 2
		default:
			return 3
		}
	}
	sort.Slice(mrs, func(i, j int) bool {
		ri, rj := stateRank(mrs[i].State), stateRank(mrs[j].State)
		if ri != rj {
			return ri < rj
		}
		pi, pj := strings.ToLower(mrs[i].Project), strings.ToLower(mrs[j].Project)
		if pi != pj {
			return pi < pj
		}
		return mrs[i].IID < mrs[j].IID
	})
}

func mrKey(project string, iid int) string {
	return strings.ToLower(strings.Trim(project, "/")) + "!" + strconv.Itoa(iid)
}

func collectRepositories(mrs []BriefMR) []string {
	seen := make(map[string]string, len(mrs))
	for _, mr := range mrs {
		p := strings.Trim(mr.Project, "/")
		if p == "" {
			continue
		}
		key := strings.ToLower(p)
		if _, ok := seen[key]; !ok {
			seen[key] = p
		}
	}
	repos := make([]string, 0, len(seen))
	for _, p := range seen {
		repos = append(repos, p)
	}
	sort.Strings(repos)
	return repos
}

var mrLinkRe = regexp.MustCompile(`(?i)(https?)://([a-z0-9](?:[a-z0-9.-]*[a-z0-9])?(?::\d+)?)/([a-z0-9_.-]+(?:/[a-z0-9_.-]+)+)/-/merge_requests/(\d+)`)

func extractIssueMRLinks(issue *youtrack.Issue) []mrLink {
	seen := map[string]struct{}{}
	var out []mrLink
	collect := func(text string) {
		for _, link := range parseMRLinks(text) {
			key := strings.ToLower(link.Host) + "/" + mrKey(link.Project, link.IID)
			if _, ok := seen[key]; ok {
				continue
			}
			seen[key] = struct{}{}
			out = append(out, link)
		}
	}
	collect(issue.Description)
	for _, c := range issue.Comments {
		collect(c.Text)
	}
	return out
}

// parseMRLinks извлекает уникальные ссылки GitLab MR из произвольного текста.
func parseMRLinks(text string) []mrLink {
	matches := mrLinkRe.FindAllStringSubmatch(text, -1)
	if len(matches) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(matches))
	out := make([]mrLink, 0, len(matches))
	for _, m := range matches {
		scheme := strings.ToLower(m[1])
		host := config.NormalizeHost(m[2])
		if host == "" {
			continue
		}
		project := strings.Trim(m[3], "/")
		if !isSafeProjectPath(project) {
			continue
		}
		iid, err := strconv.Atoi(m[4])
		if err != nil || iid <= 0 {
			continue
		}
		key := host + "/" + mrKey(project, iid)
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, mrLink{
			Host:    host,
			Project: project,
			IID:     iid,
			WebURL:  fmt.Sprintf("%s://%s/%s/-/merge_requests/%d", scheme, host, project, iid),
		})
	}
	return out
}

func isSafeProjectPath(project string) bool {
	parts := strings.Split(project, "/")
	if len(parts) < 2 {
		return false
	}
	for _, seg := range parts {
		if seg == "" || seg == "." || seg == ".." {
			return false
		}
	}
	return true
}

func filterMRLinksByHost(links []mrLink, host string) []mrLink {
	out := make([]mrLink, 0, len(links))
	for _, l := range links {
		if strings.EqualFold(l.Host, host) {
			out = append(out, l)
		}
	}
	return out
}

var uncheckedCheckboxRe = regexp.MustCompile(`^[ \t]*[-*+][ \t]+\[ \][ \t]+(.+)$`)

func extractIssueCheckboxes(issue *youtrack.Issue) []checkboxItem {
	var out []checkboxItem
	for _, text := range parseUncheckedCheckboxes(issue.Description) {
		out = append(out, checkboxItem{Source: "description", Text: text})
	}
	for i, c := range issue.Comments {
		source := fmt.Sprintf("comment#%d", i+1)
		for _, text := range parseUncheckedCheckboxes(c.Text) {
			out = append(out, checkboxItem{Source: source, Text: text})
		}
	}
	return out
}

// parseUncheckedCheckboxes достаёт пункты `- [ ] ...` из markdown, игнорируя
// содержимое fenced code blocks (``` и ~~~).
func parseUncheckedCheckboxes(md string) []string {
	if md == "" {
		return nil
	}
	lines := strings.Split(strings.ReplaceAll(md, "\r\n", "\n"), "\n")
	var out []string
	var fenceChar byte
	var fenceLen int

	for _, line := range lines {
		trimmed := strings.TrimLeft(line, " \t")
		if fenceLen > 0 {
			if isClosingFence(trimmed, fenceChar, fenceLen) {
				fenceChar = 0
				fenceLen = 0
			}
			continue
		}
		if ch, n, ok := openingFence(trimmed); ok {
			fenceChar = ch
			fenceLen = n
			continue
		}
		if m := uncheckedCheckboxRe.FindStringSubmatch(line); len(m) == 2 {
			if text := strings.TrimSpace(m[1]); text != "" {
				out = append(out, text)
			}
		}
	}
	return out
}

func openingFence(trimmed string) (byte, int, bool) {
	if len(trimmed) < 3 {
		return 0, 0, false
	}
	ch := trimmed[0]
	if ch != '`' && ch != '~' {
		return 0, 0, false
	}
	n := 0
	for n < len(trimmed) && trimmed[n] == ch {
		n++
	}
	if n < 3 {
		return 0, 0, false
	}
	rest := trimmed[n:]
	// По CommonMark info-строка за обратными кавычками не может содержать
	// обратные кавычки — иначе это инлайн-код в одной строке, а не блок.
	if ch == '`' && strings.ContainsRune(rest, '`') {
		return 0, 0, false
	}
	return ch, n, true
}

func isClosingFence(trimmed string, ch byte, minLen int) bool {
	n := 0
	for n < len(trimmed) && trimmed[n] == ch {
		n++
	}
	if n < minLen {
		return false
	}
	return strings.TrimSpace(trimmed[n:]) == ""
}

func isClosedState(state string) bool {
	switch strings.ToLower(strings.TrimSpace(state)) {
	case "done", "archived", "verified", "cancelled", "canceled":
		return true
	default:
		return false
	}
}

func isOpenState(state string) bool {
	s := strings.TrimSpace(state)
	return s != "" && !isClosedState(s)
}

func classifyLinks(ytLinks []youtrack.Link) BriefLinks {
	res := BriefLinks{
		Open:   []BriefLink{},
		Closed: []BriefLink{},
	}
	for _, link := range ytLinks {
		relation := strings.TrimSpace(link.Side())
		for _, linked := range link.Issues {
			state := strings.TrimSpace(linked.Field("State"))
			item := BriefLink{
				Relation:   relation,
				IDReadable: linked.IDReadable,
				Summary:    linked.Summary,
				State:      state,
			}
			switch {
			case isClosedState(state):
				res.Closed = append(res.Closed, item)
			case isOpenState(state):
				item.Open = true
				res.Open = append(res.Open, item)
			default:
				res.Unknown = append(res.Unknown, item)
			}
		}
	}
	sortLinks := func(list []BriefLink) {
		sort.Slice(list, func(i, j int) bool {
			ri, rj := strings.ToLower(list[i].Relation), strings.ToLower(list[j].Relation)
			if ri != rj {
				return ri < rj
			}
			return list[i].IDReadable < list[j].IDReadable
		})
	}
	sortLinks(res.Open)
	sortLinks(res.Closed)
	sortLinks(res.Unknown)
	return res
}

func buildOpenItems(links BriefLinks, mrs []BriefMR, checkboxes []checkboxItem) []OpenItem {
	items := []OpenItem{}

	// 1) Незакрытые зависимости (depends on) и подзадачи (parent for).
	for _, l := range links.Open {
		if strings.EqualFold(l.Relation, "depends on") {
			items = append(items, OpenItem{
				Kind:    "dependency",
				Ref:     l.IDReadable,
				Summary: l.Summary,
				Details: l.State,
			})
		}
	}
	for _, l := range links.Open {
		if strings.EqualFold(l.Relation, "parent for") {
			items = append(items, OpenItem{
				Kind:    "subtask",
				Ref:     l.IDReadable,
				Summary: l.Summary,
				Details: l.State,
			})
		}
	}

	// 2) Открытые MR с проблемами или просто ещё не влитые.
	for _, mr := range mrs {
		if mr.State != "opened" {
			continue
		}
		var problems []string
		if mr.Draft {
			problems = append(problems, "draft")
		}
		if mr.HasConflicts {
			problems = append(problems, "conflicts")
		}
		if strings.EqualFold(mr.PipelineStatus, "failed") {
			problems = append(problems, "pipeline: failed")
		}
		if mr.UnresolvedThreads != nil && *mr.UnresolvedThreads > 0 {
			problems = append(problems, fmt.Sprintf("unresolved threads: %d", *mr.UnresolvedThreads))
		}
		details := "open"
		if len(problems) > 0 {
			details = strings.Join(problems, ", ")
		}
		summary := mr.Title
		if summary == "" {
			summary = mr.WebURL
		}
		items = append(items, OpenItem{
			Kind:    "mr",
			Ref:     fmt.Sprintf("%s!%d", mr.Project, mr.IID),
			Summary: summary,
			Details: details,
		})
	}

	// 3) Незакрытые чекбоксы из описания и комментариев.
	for _, cb := range checkboxes {
		items = append(items, OpenItem{
			Kind:    "checkbox",
			Ref:     cb.Source,
			Summary: cb.Text,
		})
	}

	return items
}

func printBrief(w io.Writer, d BriefData) {
	fmt.Fprintf(w, "%s — %s\n", d.IDReadable, d.Summary)
	fmt.Fprintln(w, d.URL)
	names := make([]string, 0, len(d.Fields))
	for name := range d.Fields {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		fmt.Fprintf(w, "  %s: %s\n", name, d.Fields[name])
	}

	if len(d.Repositories) > 0 {
		fmt.Fprintln(w, "\n== репозитории ==")
		for _, repo := range d.Repositories {
			fmt.Fprintf(w, "  %s\n", repo)
		}
	}

	if len(d.MergeRequests) > 0 {
		header := "== merge requests =="
		if d.Sources.GitLab != "ok" {
			header = fmt.Sprintf("== merge requests (gitlab: %s) ==", d.Sources.GitLab)
		}
		fmt.Fprintf(w, "\n%s\n", header)
		for _, mr := range d.MergeRequests {
			printBriefMR(w, mr)
		}
	}

	if len(d.Links.Open) > 0 || len(d.Links.Closed) > 0 || len(d.Links.Unknown) > 0 {
		fmt.Fprintln(w, "\n== связи ==")
		if len(d.Links.Open) > 0 {
			fmt.Fprintln(w, "  открытые:")
			for _, l := range d.Links.Open {
				fmt.Fprintf(w, "    %-15s %-10s %-16s %s\n", l.Relation, l.IDReadable, l.State, l.Summary)
			}
		}
		if len(d.Links.Closed) > 0 {
			fmt.Fprintln(w, "  закрытые:")
			for _, l := range d.Links.Closed {
				fmt.Fprintf(w, "    %-15s %-10s %-16s %s\n", l.Relation, l.IDReadable, l.State, l.Summary)
			}
		}
		if len(d.Links.Unknown) > 0 {
			fmt.Fprintln(w, "  без состояния:")
			for _, l := range d.Links.Unknown {
				fmt.Fprintf(w, "    %-15s %-10s %s\n", l.Relation, l.IDReadable, l.Summary)
			}
		}
	}

	if len(d.OpenItems) == 0 {
		fmt.Fprintln(w, "\n== осталось сделать ==\n  нет открытых пунктов")
		return
	}
	fmt.Fprintf(w, "\n== осталось сделать (%d) ==\n", len(d.OpenItems))
	for _, item := range d.OpenItems {
		if item.Details != "" {
			fmt.Fprintf(w, "  [%-10s] %s (%s) — %s\n", item.Kind, item.Ref, item.Details, item.Summary)
		} else {
			fmt.Fprintf(w, "  [%-10s] %s — %s\n", item.Kind, item.Ref, item.Summary)
		}
	}
}

func printBriefMR(w io.Writer, mr BriefMR) {
	if mr.Error != "" {
		fmt.Fprintf(w, "  !%-4d [error] %s — %s (%s)\n", mr.IID, mr.Project, mr.WebURL, mr.Error)
		return
	}
	if mr.State == "" {
		fmt.Fprintf(w, "  !%-4d %s — %s\n", mr.IID, mr.Project, mr.WebURL)
		return
	}
	var meta []string
	if mr.Draft {
		meta = append(meta, "draft")
	}
	if mr.HasConflicts {
		meta = append(meta, "conflicts")
	}
	if mr.PipelineStatus != "" {
		meta = append(meta, "pipeline: "+mr.PipelineStatus)
	}
	if mr.UnresolvedThreads != nil && *mr.UnresolvedThreads > 0 {
		meta = append(meta, fmt.Sprintf("unresolved: %d", *mr.UnresolvedThreads))
	}
	suffix := ""
	if len(meta) > 0 {
		suffix = " (" + strings.Join(meta, ", ") + ")"
	}
	fmt.Fprintf(w, "  !%-4d [%s] %s — %s%s\n", mr.IID, mr.State, mr.Project, mr.Title, suffix)
	if mr.WebURL != "" {
		fmt.Fprintf(w, "        %s\n", mr.WebURL)
	}
}
