// Command embed writes POTION embeddings and today's regex question type for
// a JSONL file of questions, so the router bake-off (../bakeoff.py) works on
// exactly the vectors and types production computes.
//
//	go run -tags sqlite_fts5 ./benchmarks/router_bakeoff/embed \
//	    -in questions.jsonl -fields question,masked -regex-field question -out vecs.jsonl
//
// Each input line is a JSON object with an "id" and the named text fields.
// Each output line has the id, "regex_type" (qa.DefaultRouter on the
// -regex-field text, when set), and one vector per field under "<field>_vec".
// A field that is missing or empty gets no vector.
//
// With -exemplars, it instead embeds the embedding router's exemplar table,
// read from the Go source that defines it (internal/qa/embed_exemplars.go),
// and writes {"type", "text", "vec"} per exemplar in source order.
//
// Model files come from the go-potion cache (GO_POTION_HOME, else the user
// cache dir); a model not in the cache is downloaded on first use.
package main

import (
	"bufio"
	"encoding/json"
	"flag"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"log"
	"os"
	"strconv"
	"strings"

	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/qa"
)

func main() {
	in := flag.String("in", "", "input JSONL with an id and text fields")
	out := flag.String("out", "", "output JSONL")
	fields := flag.String("fields", "question", "comma-separated text fields to embed")
	regexField := flag.String("regex-field", "", "field to compute the regex question type on (empty: none)")
	model := flag.String("model", qa.EmbedRouterModel, "POTION model name")
	exemplars := flag.String("exemplars", "", "path to embed_exemplars.go: embed the router's exemplars instead of -in")
	flag.Parse()
	if *out == "" || (*in == "") == (*exemplars == "") {
		log.Fatal("need -out and exactly one of -in or -exemplars")
	}
	emb, err := llm.NewPotionEmbedder(*model)
	if err != nil {
		log.Fatal(err)
	}
	f, err := os.Create(*out)
	if err != nil {
		log.Fatal(err)
	}
	defer f.Close()
	w := bufio.NewWriter(f)
	defer w.Flush()
	enc := json.NewEncoder(w)

	if *exemplars != "" {
		types, texts, err := readExemplars(*exemplars)
		if err != nil {
			log.Fatal(err)
		}
		vecs, err := emb.Embed(texts)
		if err != nil {
			log.Fatal(err)
		}
		for i := range texts {
			if err := enc.Encode(map[string]any{"type": types[i], "text": texts[i], "vec": vecs[i]}); err != nil {
				log.Fatal(err)
			}
		}
		log.Printf("%d exemplars embedded with %s", len(texts), *model)
		return
	}

	rows, err := readRows(*in)
	if err != nil {
		log.Fatal(err)
	}
	names := strings.Split(*fields, ",")
	for _, name := range names {
		var texts []string
		var idx []int
		for i, r := range rows {
			if s, _ := r[name].(string); s != "" {
				texts = append(texts, s)
				idx = append(idx, i)
			}
		}
		if len(texts) == 0 {
			continue
		}
		vecs, err := emb.Embed(texts)
		if err != nil {
			log.Fatal(err)
		}
		for j, i := range idx {
			rows[i][name+"_vec"] = vecs[j]
		}
	}
	for _, r := range rows {
		o := map[string]any{"id": r["id"]}
		if *regexField != "" {
			s, _ := r[*regexField].(string)
			o["regex_type"] = string(qa.DefaultRouter.Route(s).RetrievalType)
		}
		for _, name := range names {
			if v, ok := r[name+"_vec"]; ok {
				o[name+"_vec"] = v
			}
		}
		if err := enc.Encode(o); err != nil {
			log.Fatal(err)
		}
	}
	log.Printf("%d rows embedded with %s", len(rows), *model)
}

func readRows(path string) ([]map[string]any, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var rows []map[string]any
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<24)
	for line := 1; sc.Scan(); line++ {
		if strings.TrimSpace(sc.Text()) == "" {
			continue
		}
		var r map[string]any
		if err := json.Unmarshal(sc.Bytes(), &r); err != nil {
			return nil, fmt.Errorf("%s:%d: %w", path, line, err)
		}
		rows = append(rows, r)
	}
	return rows, sc.Err()
}

// readExemplars reads the composite literal assigned to embedExemplars: a
// map from a QuestionType constant to a list of string literals.
func readExemplars(path string) (types, texts []string, err error) {
	consts := map[string]qa.QuestionType{
		"QuestionSelf": qa.QuestionSelf, "QuestionAggregative": qa.QuestionAggregative,
		"QuestionTemporal": qa.QuestionTemporal, "QuestionPreference": qa.QuestionPreference,
		"QuestionKnowledgeUpdate": qa.QuestionKnowledgeUpdate, "QuestionDefault": qa.QuestionDefault,
	}
	af, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
	if err != nil {
		return nil, nil, err
	}
	ast.Inspect(af, func(n ast.Node) bool {
		vs, ok := n.(*ast.ValueSpec)
		if !ok || len(vs.Names) != 1 || vs.Names[0].Name != "embedExemplars" || len(vs.Values) != 1 {
			return true
		}
		lit, ok := vs.Values[0].(*ast.CompositeLit)
		if !ok {
			return false
		}
		for _, el := range lit.Elts {
			kv, ok := el.(*ast.KeyValueExpr)
			if !ok {
				continue
			}
			key, ok := kv.Key.(*ast.Ident)
			if !ok {
				continue
			}
			qt, ok := consts[key.Name]
			if !ok {
				err = fmt.Errorf("unknown exemplar type %s", key.Name)
				return false
			}
			list, ok := kv.Value.(*ast.CompositeLit)
			if !ok {
				continue
			}
			for _, s := range list.Elts {
				bl, ok := s.(*ast.BasicLit)
				if !ok || bl.Kind != token.STRING {
					continue
				}
				v, uerr := strconv.Unquote(bl.Value)
				if uerr != nil {
					err = uerr
					return false
				}
				types = append(types, string(qt))
				texts = append(texts, v)
			}
		}
		return false
	})
	if err == nil && len(texts) == 0 {
		err = fmt.Errorf("no embedExemplars table in %s", path)
	}
	return types, texts, err
}
