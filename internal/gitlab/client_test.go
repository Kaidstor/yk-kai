package gitlab

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
)

func TestMatchIssueIDWordBoundary(t *testing.T) {
	cases := []struct {
		text string
		want bool
	}{
		{"PROJ-42: fix cache", true},
		{"feat/PROJ-42-cache", true},
		{"feat/proj-42_cache", true},
		{"Связано с PROJ-42.", true},
		{"PROJ-420: another issue", false},
		{"XPROJ-42: wrong prefix", false},
		{"feat/PROJ-42a-branch", false},
	}
	for _, tc := range cases {
		if got := MatchIssueID("PROJ-42", tc.text); got != tc.want {
			t.Errorf("MatchIssueID(PROJ-42, %q) = %v, ждали %v", tc.text, got, tc.want)
		}
	}
}

func TestSearchMergeRequestsFiltersAndTracksTruncated(t *testing.T) {
	// 50 записей в ответе должны выставлять truncated = true даже если после
	// пост-фильтрации по границе слова остаётся меньше элементов.
	items := make([]map[string]any, 0, searchPageLimit)
	items = append(items,
		map[string]any{
			"iid":           10,
			"title":         "PROJ-42: fix",
			"state":         "opened",
			"source_branch": "main-fix",
			"web_url":       "https://gitlab.example.com/group/svc/-/merge_requests/10",
		},
		map[string]any{
			"iid":           11,
			"title":         "unrelated title",
			"description":   "closes something",
			"source_branch": "feat/PROJ-42-cache",
			"state":         "merged",
			"web_url":       "https://gitlab.example.com/group/sub/api/-/merge_requests/11",
		},
		map[string]any{
			"iid":           12,
			"title":         "PROJ-420: false positive",
			"description":   "refers to PROJ-420",
			"source_branch": "feat/PROJ-420-other",
			"state":         "opened",
			"web_url":       "https://gitlab.example.com/group/svc/-/merge_requests/12",
		},
	)
	for len(items) < searchPageLimit {
		iid := 100 + len(items)
		items = append(items, map[string]any{
			"iid":     iid,
			"title":   fmt.Sprintf("PROJ-4200 noise %d", iid),
			"state":   "closed",
			"web_url": fmt.Sprintf("https://gitlab.example.com/group/svc/-/merge_requests/%d", iid),
		})
	}

	raw, err := json.Marshal(items)
	if err != nil {
		t.Fatal(err)
	}

	var gotPath string
	c := NewWithRunner("gitlab.example.com", func(_ context.Context, path string) ([]byte, error) {
		gotPath = path
		return raw, nil
	})

	mrs, truncated, err := c.SearchMergeRequests(context.Background(), "PROJ-42")
	if err != nil {
		t.Fatalf("неожиданная ошибка: %v", err)
	}
	if want := "merge_requests?scope=all&search=PROJ-42&per_page=50"; gotPath != want {
		t.Fatalf("путь запроса = %q, ждали %q", gotPath, want)
	}
	if !truncated {
		t.Fatal("при 50 элементах от GitLab флаг truncated обязан быть true")
	}
	if len(mrs) != 2 {
		t.Fatalf("ожидали 2 отфильтрованных MR, получили %d: %+v", len(mrs), mrs)
	}
	if mrs[0].Project != "group/svc" || mrs[0].IID != 10 {
		t.Fatalf("первый MR разобран не так: %+v", mrs[0])
	}
	if mrs[1].Project != "group/sub/api" || mrs[1].IID != 11 {
		t.Fatalf("второй MR (вложенная группа) разобран не так: %+v", mrs[1])
	}
}

func TestUnresolvedDiscussionsCount(t *testing.T) {
	payload := `[
		{"notes": [
			{"resolvable": true, "resolved": false},
			{"resolvable": true, "resolved": true},
			{"resolvable": false, "resolved": false}
		]},
		{"notes": [
			{"resolvable": true, "resolved": false}
		]}
	]`
	var gotPath string
	c := NewWithRunner("gitlab.example.com", func(_ context.Context, path string) ([]byte, error) {
		gotPath = path
		return []byte(payload), nil
	})

	n, err := c.UnresolvedDiscussionsCount(context.Background(), "group/sub/repo", 15)
	if err != nil {
		t.Fatalf("неожиданная ошибка: %v", err)
	}
	if want := "projects/group%2Fsub%2Frepo/merge_requests/15/discussions?per_page=100"; gotPath != want {
		t.Fatalf("путь запроса = %q, ждали %q", gotPath, want)
	}
	if n != 2 {
		t.Fatalf("ожидали 2 нерешённые ноты, получили %d", n)
	}
}
