package benchmarks

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"
	"testing"

	"github.com/second-moment-ai/shmem/internal/qa"
)

// TestClassifierConfusion runs qa.ClassifyQuestion (the regex classifier,
// no LLM) over every LongMemEval question and prints a gold→classified
// confusion matrix, one per split. Free and offline.
//
//	LONGMEMEVAL_PATH=.../longmemeval_oracle.json \
//	SHMEM_TEST_CLASSIFY_SPLITS=train=splits/train.txt,val=splits/val.txt \
//	go test -tags sqlite_fts5 -run TestClassifierConfusion -v ./benchmarks/
//
// A split file lists one question id per line; '#' lines are comments.
// Without SHMEM_TEST_CLASSIFY_SPLITS the whole corpus is one split, "all".
// SHMEM_TEST_CLASSIFY_SHOW=<split> also prints that split's misrouted
// questions; name only a split you are allowed to look at.
func TestClassifierConfusion(t *testing.T) {
	path := os.Getenv("LONGMEMEVAL_PATH")
	if path == "" {
		t.Skip("set LONGMEMEVAL_PATH to run the classifier confusion matrix")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read dataset: %v", err)
	}
	var items []struct {
		QuestionID   string `json:"question_id"`
		QuestionType string `json:"question_type"`
		Question     string `json:"question"`
	}
	if err := json.Unmarshal(data, &items); err != nil {
		t.Fatalf("parse dataset: %v", err)
	}

	type split struct {
		name string
		ids  map[string]bool // nil: every question
	}
	var splits []split
	if spec := os.Getenv("SHMEM_TEST_CLASSIFY_SPLITS"); spec != "" {
		for _, part := range strings.Split(spec, ",") {
			name, file, ok := strings.Cut(part, "=")
			if !ok {
				t.Fatalf("split %q: want name=path", part)
			}
			ids, err := readIDFile(file)
			if err != nil {
				t.Fatalf("split %s: %v", name, err)
			}
			splits = append(splits, split{name, ids})
		}
	} else {
		splits = []split{{"all", nil}}
	}
	show := os.Getenv("SHMEM_TEST_CLASSIFY_SHOW")

	for _, s := range splits {
		conf := map[qa.QuestionType]map[qa.QuestionType]int{}
		n, right := 0, 0
		var misses []string
		for _, it := range items {
			if s.ids != nil && !s.ids[it.QuestionID] {
				continue
			}
			gold := mapQuestionType(it.QuestionType)
			got := qa.ClassifyQuestion(it.Question)
			if conf[gold] == nil {
				conf[gold] = map[qa.QuestionType]int{}
			}
			conf[gold][got]++
			n++
			if got == gold {
				right++
			} else if show == s.name {
				misses = append(misses, fmt.Sprintf("  %s→%s [%s] %s", gold, got, it.QuestionType, it.Question))
			}
		}
		t.Logf("split %s: %d/%d agree with gold (%.1f%%)", s.name, right, n, 100*float64(right)/float64(max(n, 1)))
		golds := make([]string, 0, len(conf))
		for g := range conf {
			golds = append(golds, string(g))
		}
		sort.Strings(golds)
		for _, g := range golds {
			row := conf[qa.QuestionType(g)]
			tot := 0
			var cells []string
			for c, k := range row {
				tot += k
				if string(c) != g {
					cells = append(cells, fmt.Sprintf("%s %d", c, k))
				}
			}
			sort.Strings(cells)
			t.Logf("  %-17s n=%3d correct=%3d  misses: %s", g, tot, row[qa.QuestionType(g)], strings.Join(cells, ", "))
		}
		sort.Strings(misses)
		for _, m := range misses {
			t.Log(m)
		}
	}
}

func readIDFile(path string) (map[string]bool, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	ids := map[string]bool{}
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		ids[line] = true
	}
	return ids, sc.Err()
}
