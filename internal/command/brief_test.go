package command

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/Kaidstor/yk-kai/internal/config"
	"github.com/Kaidstor/yk-kai/internal/exit"
	"github.com/Kaidstor/yk-kai/internal/gitlab"
	"github.com/Kaidstor/yk-kai/internal/output"
	"github.com/Kaidstor/yk-kai/internal/youtrack"
)

type stubIssueGetter struct {
	issue *youtrack.Issue
	err   error
}

func (s stubIssueGetter) Get(_ context.Context, _ string, _ bool) (*youtrack.Issue, error) {
	return s.issue, s.err
}

type stubGitLab struct {
	searchMRs       []gitlab.MergeRequest
	searchTruncated bool
	searchErr       error
	getMRs          map[string]gitlab.MergeRequest
	getErrs         map[string]error
	unresolved      map[string]int
	discussionsCall []string
}

func (s *stubGitLab) SearchMergeRequests(_ context.Context, _ string) ([]gitlab.MergeRequest, bool, error) {
	return s.searchMRs, s.searchTruncated, s.searchErr
}

func (s *stubGitLab) GetMergeRequest(_ context.Context, project string, iid int) (gitlab.MergeRequest, error) {
	key := mrKey(project, iid)
	if err, ok := s.getErrs[key]; ok {
		return gitlab.MergeRequest{}, err
	}
	if mr, ok := s.getMRs[key]; ok {
		return mr, nil
	}
	return gitlab.MergeRequest{}, fmt.Errorf("404 Not Found: %s", key)
}

func (s *stubGitLab) UnresolvedDiscussionsCount(_ context.Context, project string, iid int) (int, error) {
	key := mrKey(project, iid)
	s.discussionsCall = append(s.discussionsCall, key)
	return s.unresolved[key], nil
}

func ytField(name, val string) youtrack.CustomField {
	raw, _ := json.Marshal(map[string]string{"name": val})
	return youtrack.CustomField{Name: name, Value: raw}
}

func TestParseMRLinksAndDeduplication(t *testing.T) {
	issue := &youtrack.Issue{
		Description: `
См. [основной MR](https://gitlab.example.com/group/svc/-/merge_requests/12/diffs#note_1)
и дубль https://gitlab.example.com/Group/Svc/-/merge_requests/12?tab=changes.
Ещё чужой хост: https://other.example.com/team/app/-/merge_requests/99.
`,
		Comments: []youtrack.Comment{
			{Text: "Вложенный проект: https://gitlab.example.com/group/sub/api/-/merge_requests/7"},
			{Text: "Повтор: https://gitlab.example.com/group/svc/-/merge_requests/12"},
		},
	}

	all := extractIssueMRLinks(issue)
	if len(all) != 3 {
		t.Fatalf("ожидали 3 уникальные ссылки, получили %d: %+v", len(all), all)
	}
	if all[0].WebURL != "https://gitlab.example.com/group/svc/-/merge_requests/12" {
		t.Fatalf("канонический URL с обрезкой /diffs и #note: %q", all[0].WebURL)
	}

	filtered := filterMRLinksByHost(all, "gitlab.example.com")
	if len(filtered) != 2 {
		t.Fatalf("после фильтрации по хосту ожидали 2 ссылки, получили %d: %+v", len(filtered), filtered)
	}
	if filtered[1].Project != "group/sub/api" || filtered[1].IID != 7 {
		t.Fatalf("вложенный проект разобран не так: %+v", filtered[1])
	}
}

func TestParseUncheckedCheckboxesSkipsCodeBlocks(t *testing.T) {
	md := strings.Join([]string{
		"- [ ] проверить миграцию",
		"- [x] уже готово",
		"- [X] тоже готово",
		"```markdown",
		"- [ ] пример в коде с обратными кавычками",
		"```",
		"~~~",
		"- [ ] пример в коде с тильдами",
		"~~~",
		"  * [ ] вложенный чекбокс",
		"Текст с инлайн-кодом ```- [ ] не блок``` внутри строки",
		"- [ ] финальный шаг",
	}, "\n")

	got := parseUncheckedCheckboxes(md)
	want := []string{
		"проверить миграцию",
		"вложенный чекбокс",
		"финальный шаг",
	}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("чекбоксы:\nполучили: %q\nждали:    %q", got, want)
	}
}

func TestRunBriefAssemblesOpenItemsAndMergesGitLab(t *testing.T) {
	issue := &youtrack.Issue{
		ID:         "2-100",
		IDReadable: "PROJ-42",
		Summary:    "Кэширование ответов",
		Description: strings.Join([]string{
			"MR: https://gitlab.example.com/group/svc/-/merge_requests/12",
			"Закрытый: https://gitlab.example.com/group/ui/-/merge_requests/5",
			"Недоступный: https://gitlab.example.com/group/secret/-/merge_requests/9",
			"",
			"- [ ] обновить конфиг",
			"```",
			"- [ ] не считать внутри кода",
			"```",
		}, "\n"),
		Fields: []youtrack.CustomField{
			ytField("State", "In Progress"),
			ytField("Type", "Feature"),
		},
		Comments: []youtrack.Comment{
			{Text: "- [ ] проверить метрики"},
		},
		Links: []youtrack.Link{
			{
				Direction: "INWARD",
				LinkType:  youtrack.LinkType{Name: "Depend", SourceToTarget: "is required for", TargetToSource: "depends on"},
				Issues: []youtrack.Issue{
					{IDReadable: "PROJ-10", Summary: "Открытая зависимость", Fields: []youtrack.CustomField{ytField("State", "In Progress")}},
					{IDReadable: "PROJ-11", Summary: "Закрытая зависимость", Fields: []youtrack.CustomField{ytField("State", "Done")}},
				},
			},
			{
				Direction: "OUTWARD",
				LinkType:  youtrack.LinkType{Name: "Depend", SourceToTarget: "is required for", TargetToSource: "depends on"},
				Issues: []youtrack.Issue{
					{IDReadable: "PROJ-50", Summary: "Следующая задача", Fields: []youtrack.CustomField{ytField("State", "To Do")}},
				},
			},
			{
				Direction: "OUTWARD",
				LinkType:  youtrack.LinkType{Name: "Subtask", SourceToTarget: "parent for", TargetToSource: "subtask of"},
				Issues: []youtrack.Issue{
					{IDReadable: "PROJ-43", Summary: "Дочерняя открыта", Fields: []youtrack.CustomField{ytField("State", "To Do")}},
					{IDReadable: "PROJ-44", Summary: "Дочерняя в архиве", Fields: []youtrack.CustomField{ytField("State", "Archived")}},
				},
			},
			{
				Direction: "INWARD",
				LinkType:  youtrack.LinkType{Name: "Subtask", SourceToTarget: "parent for", TargetToSource: "subtask of"},
				Issues: []youtrack.Issue{
					{IDReadable: "PROJ-1", Summary: "Родительский эпик", Fields: []youtrack.CustomField{ytField("State", "In Progress")}},
				},
			},
		},
	}

	gl := &stubGitLab{
		searchMRs: []gitlab.MergeRequest{
			{
				Project:             "group/svc",
				IID:                 12,
				Title:               "PROJ-42: cache",
				State:               "opened",
				Draft:               true,
				HasConflicts:        true,
				PipelineStatus:      "failed",
				DetailedMergeStatus: "draft_status",
				WebURL:              "https://gitlab.example.com/group/svc/-/merge_requests/12",
			},
		},
		getMRs: map[string]gitlab.MergeRequest{
			"group/ui!5": {
				Project: "group/ui",
				IID:     5,
				Title:   "PROJ-42: ui",
				State:   "merged",
				WebURL:  "https://gitlab.example.com/group/ui/-/merge_requests/5",
			},
		},
		getErrs: map[string]error{
			"group/secret!9": errors.New("403 Forbidden"),
		},
		unresolved: map[string]int{
			"group/svc!12": 2,
		},
	}

	var out bytes.Buffer
	p := &output.Printer{Out: &out, Err: &bytes.Buffer{}}
	cfg := config.Config{Host: "https://example.youtrack.cloud", Project: "PROJ", GitLabHost: "gitlab.example.com"}

	code := runBrief(context.Background(), p, "PROJ-42", cfg, stubIssueGetter{issue: issue}, briefOptions{},
		func(_ string) (gitlab.API, error) { return gl, nil })
	if code != exit.OK {
		t.Fatalf("код выхода = %d, ждали 0; вывод:\n%s", code, out.String())
	}

	var env struct {
		Exit int       `json:"exit"`
		Data BriefData `json:"data"`
	}
	if err := json.Unmarshal(out.Bytes(), &env); err != nil {
		t.Fatalf("не разобрать JSON: %v\n%s", err, out.String())
	}

	if env.Data.IDReadable != "PROJ-42" || env.Data.ID != "PROJ-42" {
		t.Fatalf("idReadable/id обязаны быть PROJ-42: %+v", env.Data)
	}
	if env.Data.Sources.GitLab != "ok" || env.Data.Sources.YouTrack != "ok" {
		t.Fatalf("sources: %+v", env.Data.Sources)
	}

	// UnresolvedDiscussionsCount обязан вызываться ТОЛЬКО для открытых MR.
	if len(gl.discussionsCall) != 1 || gl.discussionsCall[0] != "group/svc!12" {
		t.Fatalf("discussions вызывались не только для открытых MR: %v", gl.discussionsCall)
	}

	// Проверяем дедупликацию found_via=both и обработку 403 по отдельному MR.
	byRef := map[string]BriefMR{}
	for _, mr := range env.Data.MergeRequests {
		byRef[fmt.Sprintf("%s!%d", mr.Project, mr.IID)] = mr
	}
	if byRef["group/svc!12"].FoundVia != "both" {
		t.Fatalf("ожидали found_via=both для group/svc!12: %+v", byRef["group/svc!12"])
	}
	if byRef["group/secret!9"].Error != "403 Forbidden" {
		t.Fatalf("ошибка по отдельному MR должна фиксироваться в mr.error: %+v", byRef["group/secret!9"])
	}

	// Проверяем детерминированный список openItems:
	// 1) depends on (PROJ-10), parent for (PROJ-43) — без subtask of (PROJ-1) и без is required for (PROJ-50)
	// 2) открытый MR с проблемами
	// 3) чекбоксы из description и comment#1
	if len(env.Data.OpenItems) != 5 {
		t.Fatalf("ожидали 5 openItems, получили %d: %+v", len(env.Data.OpenItems), env.Data.OpenItems)
	}
	if env.Data.OpenItems[0].Kind != "dependency" || env.Data.OpenItems[0].Ref != "PROJ-10" {
		t.Fatalf("openItems[0]: %+v", env.Data.OpenItems[0])
	}
	if env.Data.OpenItems[1].Kind != "subtask" || env.Data.OpenItems[1].Ref != "PROJ-43" {
		t.Fatalf("openItems[1]: %+v", env.Data.OpenItems[1])
	}
	if env.Data.OpenItems[2].Kind != "mr" ||
		env.Data.OpenItems[2].Details != "draft, conflicts, pipeline: failed, unresolved threads: 2" {
		t.Fatalf("openItems[2]: %+v", env.Data.OpenItems[2])
	}
	if env.Data.OpenItems[3].Kind != "checkbox" || env.Data.OpenItems[3].Ref != "description" || env.Data.OpenItems[3].Summary != "обновить конфиг" {
		t.Fatalf("openItems[3]: %+v", env.Data.OpenItems[3])
	}
	if env.Data.OpenItems[4].Kind != "checkbox" || env.Data.OpenItems[4].Ref != "comment#1" || env.Data.OpenItems[4].Summary != "проверить метрики" {
		t.Fatalf("openItems[4]: %+v", env.Data.OpenItems[4])
	}
}

func TestRunBriefGracefulDegradationWhenGitLabUnavailable(t *testing.T) {
	issue := &youtrack.Issue{
		ID:          "2-200",
		IDReadable:  "PROJ-77",
		Summary:     "Задача с MR при недоступном glab",
		Description: "MR: https://gitlab.example.com/group/svc/-/merge_requests/3\n- [ ] сделать шаг",
		Fields:      []youtrack.CustomField{ytField("State", "To Do")},
	}

	var out bytes.Buffer
	p := &output.Printer{Out: &out, Err: &bytes.Buffer{}}
	// gitlab_host не задан в конфиге — должен взяться из ссылки в описании,
	// после чего отказ создания glab не должен ронять команду.
	cfg := config.Config{Host: "https://example.youtrack.cloud", Project: "PROJ"}

	var requestedHost string
	code := runBrief(context.Background(), p, "PROJ-77", cfg, stubIssueGetter{issue: issue}, briefOptions{},
		func(host string) (gitlab.API, error) {
			requestedHost = host
			return nil, errors.New("glab не найден в PATH")
		})
	if code != exit.OK {
		t.Fatalf("при отказе glab код выхода обязан быть 0, получили %d", code)
	}
	if requestedHost != "gitlab.example.com" {
		t.Fatalf("хост из ссылки не подставился: %q", requestedHost)
	}

	var env struct {
		Exit    int       `json:"exit"`
		Warning []string  `json:"warning"`
		Data    BriefData `json:"data"`
	}
	if err := json.Unmarshal(out.Bytes(), &env); err != nil {
		t.Fatalf("не разобрать JSON: %v\n%s", err, out.String())
	}
	if env.Data.IDReadable != "PROJ-77" {
		t.Fatalf("idReadable потерян: %q", env.Data.IDReadable)
	}
	if env.Data.Sources.GitLab != "unavailable" {
		t.Fatalf("sources.gitlab = %q, ждали unavailable", env.Data.Sources.GitLab)
	}
	if len(env.Warning) == 0 {
		t.Fatal("при недоступности GitLab обязательно нужно предупреждение в warning")
	}
	if len(env.Data.MergeRequests) != 1 || env.Data.MergeRequests[0].FoundVia != "text" {
		t.Fatalf("сырая ссылка из текста должна сохраниться: %+v", env.Data.MergeRequests)
	}
	if len(env.Data.OpenItems) != 1 || env.Data.OpenItems[0].Kind != "checkbox" {
		t.Fatalf("открытый чекбокс из YouTrack должен сохраниться: %+v", env.Data.OpenItems)
	}

	// С --no-gitlab фабрика GitLab не вызывается, статус skipped, код 0.
	out.Reset()
	pSkip := &output.Printer{Out: &out, Err: &bytes.Buffer{}}
	called := false
	code = runBrief(context.Background(), pSkip, "PROJ-77", cfg, stubIssueGetter{issue: issue},
		briefOptions{noGitLab: true},
		func(_ string) (gitlab.API, error) {
			called = true
			return nil, errors.New("не должно вызываться")
		})
	if code != exit.OK || called {
		t.Fatalf("--no-gitlab: code=%d called=%v", code, called)
	}
	env.Warning = nil
	if err := json.Unmarshal(out.Bytes(), &env); err != nil {
		t.Fatalf("не разобрать JSON (--no-gitlab): %v", err)
	}
	if env.Data.Sources.GitLab != "skipped" || len(env.Warning) == 0 {
		t.Fatalf("--no-gitlab: sources=%+v warning=%v", env.Data.Sources, env.Warning)
	}
}
