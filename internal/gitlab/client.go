// Package gitlab — тонкий read-only клиент GitLab поверх `glab api`.
//
// Токены и сертификаты хранит и использует сам `glab` — здесь нет отдельного
// HTTP-клиента и дублирования авторизации.
package gitlab

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"time"

	"github.com/Kaidstor/yk-kai/internal/config"
)

const (
	searchPageLimit      = 50
	discussionsPageLimit = 100
	maxDiscussionPages   = 10
	glabRequestTimeout   = 20 * time.Second
)

// glabCandidates — у агента PATH бывает урезан, и exec.LookPath не находит glab.
var glabCandidates = []string{
	"/opt/homebrew/bin/glab",
	"/usr/local/bin/glab",
	"/usr/bin/glab",
}

// API — read-only операции GitLab, нужные команде brief.
type API interface {
	SearchMergeRequests(ctx context.Context, issueID string) ([]MergeRequest, bool, error)
	GetMergeRequest(ctx context.Context, projectPath string, iid int) (MergeRequest, error)
	UnresolvedDiscussionsCount(ctx context.Context, projectPath string, iid int) (int, bool, error)
}

// Runner выполняет GET-запрос к GitLab REST API (путь без ведущего слэша и
// без /api/v4). Вынесен параметром для подмены в юнит-тестах.
type Runner func(ctx context.Context, path string) ([]byte, error)

// MergeRequest — нормализованное представление MR из GitLab REST API.
type MergeRequest struct {
	Project             string
	IID                 int
	Title               string
	Description         string
	State               string
	Draft               bool
	TargetBranch        string
	SourceBranch        string
	DetailedMergeStatus string
	HasConflicts        bool
	PipelineStatus      string
	WebURL              string
}

// Client ходит в GitLab через `glab api --method GET --hostname=<host> -- <path>`.
type Client struct {
	host string
	run  Runner
}

// New валидирует хост, ищет бинарь glab и создаёт read-only клиент.
func New(host string) (*Client, error) {
	clean := config.NormalizeHost(host)
	if clean == "" {
		return nil, fmt.Errorf("некорректный хост GitLab: %q", host)
	}
	bin, err := findGlab()
	if err != nil {
		return nil, err
	}
	return &Client{
		host: clean,
		run:  execRunner(bin, clean),
	}, nil
}

// NewWithRunner создаёт клиент поверх пользовательского Runner (для тестов).
func NewWithRunner(host string, run Runner) *Client {
	return &Client{host: config.NormalizeHost(host), run: run}
}

func findGlab() (string, error) {
	if bin, err := exec.LookPath("glab"); err == nil {
		return bin, nil
	}
	for _, candidate := range glabCandidates {
		if fi, err := os.Stat(candidate); err == nil && !fi.IsDir() {
			return candidate, nil
		}
	}
	return "", errors.New("glab не найден в PATH")
}

func execRunner(bin, host string) Runner {
	return func(ctx context.Context, path string) ([]byte, error) {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		callCtx, cancel := context.WithTimeout(ctx, glabRequestTimeout)
		defer cancel()

		cmd := exec.CommandContext(callCtx, bin, "api", "--method", "GET", "--hostname="+host, "--", path)
		// Гоча: без HOME glab не находит конфиг авторизации и системное
		// хранилище сертификатов.
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			cmd.Env = append(os.Environ(), "HOME="+home)
		} else {
			cmd.Env = os.Environ()
		}

		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr

		if err := cmd.Run(); err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if errors.Is(callCtx.Err(), context.DeadlineExceeded) {
				return nil, fmt.Errorf("glab api: таймаут %s", glabRequestTimeout)
			}
			code := -1
			if cmd.ProcessState != nil {
				code = cmd.ProcessState.ExitCode()
			}
			// Решение по коду возврата: glab иногда пишет служебное в stderr и при успехе.
			return nil, errors.New(formatGlabError(stderr.String(), stdout.String(), code))
		}
		return stdout.Bytes(), nil
	}
}

func (c *Client) get(ctx context.Context, path string, out any) error {
	raw, err := c.run(ctx, path)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("ответ GitLab (%s) не разбирается как JSON: %w", path, err)
	}
	return nil
}

type apiMergeRequest struct {
	IID                 int    `json:"iid"`
	Title               string `json:"title"`
	Description         string `json:"description"`
	State               string `json:"state"`
	Draft               bool   `json:"draft"`
	WorkInProgress      bool   `json:"work_in_progress"`
	TargetBranch        string `json:"target_branch"`
	SourceBranch        string `json:"source_branch"`
	DetailedMergeStatus string `json:"detailed_merge_status"`
	MergeStatus         string `json:"merge_status"`
	HasConflicts        bool   `json:"has_conflicts"`
	WebURL              string `json:"web_url"`
	References          struct {
		Full string `json:"full"`
	} `json:"references"`
	HeadPipeline *struct {
		Status string `json:"status"`
	} `json:"head_pipeline"`
	Pipeline *struct {
		Status string `json:"status"`
	} `json:"pipeline"`
}

func (r apiMergeRequest) toMergeRequest(fallbackProject string) MergeRequest {
	project := projectFromMR(r.WebURL, r.References.Full)
	if project == "" {
		project = fallbackProject
	}
	status := r.DetailedMergeStatus
	if status == "" {
		status = r.MergeStatus
	}
	pipelineStatus := ""
	switch {
	case r.HeadPipeline != nil && r.HeadPipeline.Status != "":
		pipelineStatus = r.HeadPipeline.Status
	case r.Pipeline != nil && r.Pipeline.Status != "":
		pipelineStatus = r.Pipeline.Status
	}
	return MergeRequest{
		Project:             project,
		IID:                 r.IID,
		Title:               r.Title,
		Description:         r.Description,
		State:               r.State,
		Draft:               r.Draft || r.WorkInProgress,
		TargetBranch:        r.TargetBranch,
		SourceBranch:        r.SourceBranch,
		DetailedMergeStatus: status,
		HasConflicts:        r.HasConflicts,
		PipelineStatus:      pipelineStatus,
		WebURL:              r.WebURL,
	}
}

func projectFromMR(webURL, refFull string) string {
	if webURL != "" {
		if u, err := url.Parse(webURL); err == nil {
			if idx := strings.Index(u.Path, "/-/merge_requests/"); idx > 0 {
				return strings.Trim(u.Path[:idx], "/")
			}
		}
	}
	if idx := strings.IndexByte(refFull, '!'); idx > 0 {
		return strings.Trim(refFull[:idx], "/")
	}
	return ""
}

// SearchMergeRequests ищет MR по идентификатору задачи и отфильтровывает
// ложные префиксные совпадения по границе слова (PROJ-42 не матчит PROJ-420).
// Если GitLab вернул ровно 50 элементов, truncated == true.
func (c *Client) SearchMergeRequests(ctx context.Context, issueID string) ([]MergeRequest, bool, error) {
	path := fmt.Sprintf("merge_requests?scope=all&search=%s&per_page=%d",
		url.QueryEscape(issueID), searchPageLimit)

	var raw []apiMergeRequest
	if err := c.get(ctx, path, &raw); err != nil {
		return nil, false, err
	}

	truncated := len(raw) >= searchPageLimit
	re, err := compileIssuePattern(issueID)
	if err != nil {
		return nil, truncated, nil
	}

	out := make([]MergeRequest, 0, len(raw))
	for _, item := range raw {
		mr := item.toMergeRequest("")
		if re.MatchString(mr.Title) || re.MatchString(mr.Description) || re.MatchString(mr.SourceBranch) {
			out = append(out, mr)
		}
	}
	return out, truncated, nil
}

// GetMergeRequest загружает один MR по пути проекта и номеру iid.
func (c *Client) GetMergeRequest(ctx context.Context, projectPath string, iid int) (MergeRequest, error) {
	path := fmt.Sprintf("projects/%s/merge_requests/%d", url.PathEscape(projectPath), iid)
	var raw apiMergeRequest
	if err := c.get(ctx, path, &raw); err != nil {
		return MergeRequest{}, err
	}
	return raw.toMergeRequest(projectPath), nil
}

// UnresolvedDiscussionsCount считает нерешённые треды (discussion, где есть
// хотя бы одна нота с resolvable && !resolved), обходя страницы до потолка
// maxDiscussionPages. Возвращает (count, truncated, err).
func (c *Client) UnresolvedDiscussionsCount(ctx context.Context, projectPath string, iid int) (int, bool, error) {
	type discussion struct {
		Notes []struct {
			Resolvable bool `json:"resolvable"`
			Resolved   bool `json:"resolved"`
		} `json:"notes"`
	}

	count := 0
	truncated := false
	escaped := url.PathEscape(projectPath)
	for page := 1; page <= maxDiscussionPages; page++ {
		if ctx.Err() != nil {
			return 0, false, ctx.Err()
		}
		path := fmt.Sprintf("projects/%s/merge_requests/%d/discussions?per_page=%d&page=%d",
			escaped, iid, discussionsPageLimit, page)
		var batch []discussion
		if err := c.get(ctx, path, &batch); err != nil {
			return 0, false, err
		}
		for _, d := range batch {
			for _, n := range d.Notes {
				if n.Resolvable && !n.Resolved {
					count++
					break
				}
			}
		}
		if len(batch) < discussionsPageLimit {
			break
		}
		if page == maxDiscussionPages {
			truncated = true
		}
	}
	return count, truncated, nil
}

// MatchIssueID проверяет вхождение идентификатора задачи в текст с учётом
// буквенно-цифровых границ: PROJ-42 матчит `PROJ-42: fix` и `feat/PROJ-42-cache`,
// но не `PROJ-420` или `APROJ-42`.
func MatchIssueID(issueID, text string) bool {
	re, err := compileIssuePattern(issueID)
	if err != nil {
		return false
	}
	return re.MatchString(text)
}

func compileIssuePattern(issueID string) (*regexp.Regexp, error) {
	trimmed := strings.TrimSpace(issueID)
	if trimmed == "" {
		return nil, errors.New("пустой id задачи")
	}
	pattern := `(?i)(?:^|[^\p{L}\p{N}])` + regexp.QuoteMeta(trimmed) + `(?:$|[^\p{L}\p{N}])`
	return regexp.Compile(pattern)
}

var (
	reANSI    = regexp.MustCompile("\x1b\\[[0-9;?]*[a-zA-Z]")
	reBanner  = regexp.MustCompile(`^(?:ERROR|WARNING|INFO|NOTE|TIP|SUCCESS|DEBUG)!?:?$`)
	reSpacing = regexp.MustCompile(`[ \t]+`)
)

const maxErrorRunes = 400

func formatGlabError(stderrText, stdoutText string, code int) string {
	msg := cleanGlabOutput(stderrText)
	if msg == "" {
		msg = cleanGlabOutput(stdoutText)
	}
	if msg == "" {
		return fmt.Sprintf("glab api завершился с кодом %d", code)
	}
	return msg
}

func cleanGlabOutput(raw string) string {
	lines := strings.Split(reANSI.ReplaceAllString(raw, ""), "\n")
	parts := make([]string, 0, len(lines))
	first := true
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if first {
			first = false
			if reBanner.MatchString(line) {
				continue
			}
		}
		parts = append(parts, line)
	}
	msg := strings.TrimSpace(reSpacing.ReplaceAllString(strings.Join(parts, " "), " "))
	if r := []rune(msg); len(r) > maxErrorRunes {
		return string(r[:maxErrorRunes]) + "…"
	}
	return msg
}
