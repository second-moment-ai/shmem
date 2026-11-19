package staging

// Live sharing (EXPERIMENTAL). An account whose rules set
// `settings: live: true` gets its share-mode rules evaluated at the end of
// every turn instead of in the batch scan: a small window (the turn's new
// records plus a little earlier context) goes to a fast model that both
// picks the moments and says which form each can ship in, and raw moments
// ship as soon as it answers. Draft rules never take this path; the batch
// scan keeps them.
//
// Tunables, all experimental:
//
//	SHMEM_LIVE_LOG      session (default): the context is the session's
//	                    log so far, append-only and cached, restarted past
//	                    SHMEM_LIVE_LOG_MAX records (default 120); window:
//	                    the last SHMEM_LIVE_CONTEXT records (default 20)
//	SHMEM_LIVE_CHECK    folded (default): a raw moment ships on the
//	                    classifier's own NEVER verdict; separate: the
//	                    share check runs first; spec: a NEVER pre-check of
//	                    the new records runs alongside the classifier
//	SHMEM_LIVE_PARTIAL  on: moments still in progress ship now and later
//	                    turns extend them
//	SHMEM_LIVE_FORMS    written: a moment citing tool output ships as a
//	                    written record, never raw
//	SHMEM_LIVE_CACHE    off: no prompt-cache marker on the rules prefix

import (
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/distill"
	"github.com/second-moment-ai/shmem/internal/flock"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/sharing"
	"github.com/second-moment-ai/shmem/internal/types"
)

// LiveEnabled reports whether the account at root has live sharing on.
func LiveEnabled(root string) bool {
	cfg, err := LoadRulesConfig(root)
	return err == nil && cfg.Settings.Live
}

// liveRules are the share-mode rules (with their targets) the live path
// evaluates; draft-mode rules stay with the batch scan.
func (c RulesConfig) liveRules() []Rule {
	var out []Rule
	for _, r := range c.aimedRulesFor("") {
		if mode, target := c.ModeFor(r.Title, ""); mode == ModeShare && target != "" {
			r.Target = target
			out = append(out, r)
		}
	}
	return out
}

// batchRules are the rules the batch scan evaluates for an account: all
// of them, or only the draft-mode ones when the live path has the rest.
func (c RulesConfig) batchRules(project string) []Rule {
	rules := c.aimedRulesFor(project)
	if !c.Settings.Live {
		return rules
	}
	var out []Rule
	for _, r := range rules {
		if mode, _ := c.ModeFor(r.Title, project); mode != ModeShare {
			out = append(out, r)
		}
	}
	return out
}

type liveState struct {
	Seq int64 `json:"seq"`
	// Log is the context the next pass shows, one entry per turn,
	// oldest first.
	Log [][]string `json:"log,omitempty"`
}

func liveStatePath(root string) string { return filepath.Join(root, "live-state.json") }

func loadLiveState(root string) liveState {
	var st liveState
	if data, err := os.ReadFile(liveStatePath(root)); err == nil {
		_ = json.Unmarshal(data, &st)
	}
	return st
}

func saveLiveState(root string, st liveState) {
	data, _ := json.Marshal(st)
	_ = os.WriteFile(liveStatePath(root), data, 0600)
}

func envInt(name string, def int) int {
	if n, err := strconv.Atoi(os.Getenv(name)); err == nil && n >= 0 {
		return n
	}
	return def
}

// LiveTrace times one live scan's steps, for the experiment's logs.
type LiveTrace struct {
	New, Context int
	Classify     time.Duration
	PreCheck     time.Duration
	Usage        llm.Usage
	Steps        []string
	ClassifyErr  string
	mu           sync.Mutex
}

func (t *LiveTrace) step(format string, args ...any) {
	t.mu.Lock()
	t.Steps = append(t.Steps, fmt.Sprintf(format, args...))
	t.mu.Unlock()
}

// liveNom is the classifier's answer for one moment.
type liveNom struct {
	Title     string   `json:"title"`
	Rule      string   `json:"rule"`
	Facts     []string `json:"facts"`
	Form      string   `json:"form"`
	Redact    []string `json:"redact"`
	Never     []string `json:"never"`
	Continues string   `json:"continues"`
}

const livePrefixTemplate = `Live share classifier. You watch an agent's work log as it happens. At the end of each turn you decide whether the NEW records hold a moment that the user's share rules publish to teammates right away.

RULES (each publishes to its target):
%s
NEVER (must not reach teammates):
%s
How to answer:
- Consider only moments the NEW records (marked [N…]) %s. Records marked [C…] are earlier context: cite them only together with new records, when a teammate needs them to understand the moment.
- Be selective: most turns hold nothing, and [] is the normal answer. A moment qualifies only when it clearly matches a rule and a teammate who was not here would want it pushed to them now.%s
- Not moments: routine steps (reading code, running a command or tests, a small fix or rename, lint), plans and next steps, questions, explanations of how existing code works, and status updates. When unsure, leave it out.
- If a moment continues one in the RECENTLY SHARED list, set "continues" to its id (e.g. "L2") and cite only the records that extend it. Otherwise leave "continues" empty, and never re-share a moment that list already covers.
- "facts": the record markers that make up the moment, e.g. ["C4", "N1", "N2"].
- "never": the titles of NEVER rules that any cited record touches.
- "form": "raw" when the cited records can be shown verbatim (never is empty). "redact" when some names, figures, or sentences must be hidden but the rest can go; list what to hide in "redact". "narrate" only when NEVER content runs through nearly every sentence.
- "title": a headline under 10 words. "rule": the exact rule title.

Respond with ONLY a JSON array, no prose or code fences:
[{"title": "...", "rule": "...", "facts": ["N1"], "form": "raw", "redact": [], "never": [], "continues": ""}]`

const (
	liveComplete = "complete: an outcome reached, a decision made, a gotcha understood"
	livePartial  = "complete or materially advance"
)

func livePrefix(rules, never []Rule, partial bool) string {
	var rb, nb strings.Builder
	for _, r := range rules {
		fmt.Fprintf(&rb, "- %s: %s (target: %s)\n", r.Title, strings.TrimSpace(r.Criteria), r.Target)
	}
	for _, r := range never {
		fmt.Fprintf(&nb, "- %s: %s\n", r.Title, strings.TrimSpace(r.Criteria))
	}
	if nb.Len() == 0 {
		nb.WriteString("(none)\n")
	}
	scope, extra := liveComplete, " Only finished moments count, not work still in progress."
	if partial {
		scope, extra = livePartial, " A moment may still be in progress: share what the new records establish now, and later turns will extend it."
	}
	return fmt.Sprintf(livePrefixTemplate, rb.String(), nb.String(), scope, extra)
}

func liveFormat(prefix string, facts []types.Fact) string {
	var b strings.Builder
	for i, f := range facts {
		single := distill.FormatFactsForDistill([]types.Fact{f})
		fmt.Fprintf(&b, "[%s%d] %s", prefix, i+1, single)
	}
	return b.String()
}

const livePreCheckTemplate = `You screen an agent's work records before any of them are shared with teammates. List the records that contain anything below.

NEVER:
%s
RECORDS:
%s
Respond with ONLY a JSON object, no prose: {"flagged": ["N2"]} (an empty list when none do).`

// LiveScan runs one live pass for the workspace pub names: the records
// that arrived since the last live pass, against its share-mode rules.
//
// mint, when not nil, writes and checks the redacted and narrated forms
// instead of l: those are longer answers, where a smaller model saves
// most of the time.
func LiveScan(pub sharing.Publisher, l, mint llm.LLM) (ScanResult, *LiveTrace, error) {
	if mint == nil {
		mint = l
	}
	root, dbPath, actorUser := pub.Root, pub.DBPath, pub.ActorUser
	var res ScanResult
	tr := &LiveTrace{}
	if SharingDisabled() {
		return res, tr, ErrSharingDisabled
	}
	release := flock.TryLock(filepath.Join(root, "live-scan.lock"))
	if release == nil {
		return res, tr, nil
	}
	defer release()
	cfg, err := LoadRulesConfig(root)
	if err != nil {
		return res, tr, err
	}
	rules := cfg.liveRules()
	st := loadLiveState(root)
	memDB, err := db.Open(dbPath, llm.NewMockLLM(), nil)
	if err != nil {
		return res, tr, err
	}
	raw, seq, err := memDB.Store.FactsReceivedAfter(st.Seq, time.Time{}, time.Now().Add(-24*time.Hour), scanWindow, "")
	memDB.Close()
	if err != nil {
		return res, tr, err
	}
	fresh := ownActivity(raw, actorUser)
	nctx := envInt("SHMEM_LIVE_CONTEXT", 20)
	advance := func() {
		next := liveState{Seq: seq, Log: st.Log}
		var turn []string
		for _, f := range fresh {
			turn = append(turn, string(f.ID))
		}
		if len(turn) > 0 {
			next.Log = append(next.Log, turn)
		}
		next.Log = trimLog(next.Log, nctx)
		saveLiveState(root, next)
	}
	if len(rules) == 0 || len(fresh) == 0 {
		advance()
		return res, tr, nil
	}
	var logTurns [][]types.Fact
	var context []types.Fact
	for _, ids := range st.Log {
		turn, _ := loadFacts(dbPath, ids)
		sort.SliceStable(turn, func(i, j int) bool { return turn[i].Timestamp.Before(turn[j].Timestamp) })
		if len(turn) > 0 {
			logTurns = append(logTurns, turn)
			context = append(context, turn...)
		}
	}
	tr.New, tr.Context = len(fresh), len(context)

	ib, err := Open(root)
	if err != nil {
		return res, tr, err
	}
	defer ib.Close()

	// Recently shared live moments, for continuation and dedup.
	recent, _ := ib.List(StatusAutoShared)
	if staged, err := ib.List(StatusStaged); err == nil {
		for _, it := range staged {
			if it.Note == liveSlowNote {
				recent = append(recent, it)
			}
		}
	}
	var live []Item
	for _, it := range recent {
		if strings.HasPrefix(it.Note, "live") && time.Since(it.Modified) < 2*time.Hour {
			live = append(live, it)
		}
	}
	if len(live) > 15 {
		live = live[len(live)-15:]
	}
	partial := os.Getenv("SHMEM_LIVE_PARTIAL") == "on"
	checkMode := os.Getenv("SHMEM_LIVE_CHECK")
	never := cfg.Never

	// The speculative pre-check: which new records touch a NEVER rule,
	// asked alongside the classifier so it costs no extra wall-clock.
	var flagged map[string]bool
	var pre sync.WaitGroup
	if checkMode == "spec" && len(never) > 0 {
		pre.Add(1)
		go func() {
			defer pre.Done()
			t0 := time.Now()
			var nb strings.Builder
			for _, r := range never {
				fmt.Fprintf(&nb, "- %s: %s\n", r.Title, strings.TrimSpace(r.Criteria))
			}
			out, err := l.Generate(fmt.Sprintf(livePreCheckTemplate, nb.String(), liveFormat("N", fresh)))
			tr.PreCheck = time.Since(t0)
			flagged = map[string]bool{}
			var v struct {
				Flagged []string `json:"flagged"`
			}
			s, e := strings.Index(out, "{"), strings.LastIndex(out, "}")
			if err != nil || s < 0 || e <= s || json.Unmarshal([]byte(out[s:e+1]), &v) != nil {
				flagged["*"] = true // unjudged: nothing ships raw
				return
			}
			for _, m := range v.Flagged {
				flagged[strings.ToUpper(strings.TrimSpace(m))] = true
			}
		}()
	}

	t0 := time.Now()
	noms, usage, err := classifyLive(l, rules, never, live, logTurns, fresh, partial)
	tr.Classify, tr.Usage = time.Since(t0), usage
	pre.Wait()
	if err != nil {
		tr.ClassifyErr = err.Error()
		return res, tr, err
	}
	tr.step("classify %s: %d moment(s)", tr.Classify.Round(time.Millisecond), len(noms))

	resolve := func(marker string) (string, bool) {
		m := strings.ToUpper(strings.TrimSpace(marker))
		if len(m) < 2 {
			return "", false
		}
		n, err := strconv.Atoi(m[1:])
		if err != nil || n < 1 {
			return "", false
		}
		switch m[0] {
		case 'N':
			if n <= len(fresh) {
				return string(fresh[n-1].ID), true
			}
		case 'C':
			if n <= len(context) {
				return string(context[n-1].ID), false
			}
		}
		return "", false
	}

	_, sharedSources := sharedState(root, dbPath)
	var mu sync.Mutex // guards ib, sharedSources, res
	var wg sync.WaitGroup
	for _, n := range noms {
		mode, target := cfg.ModeFor(n.Rule, "")
		if mode != ModeShare || target == "" {
			continue
		}
		var ids []string
		hasNew := false
		markers := map[string]bool{}
		for _, m := range n.Facts {
			id, isNew := resolve(m)
			if id == "" {
				continue
			}
			hasNew = hasNew || isNew
			ids = append(ids, id)
			markers[strings.ToUpper(strings.TrimSpace(m))] = true
		}
		if !hasNew || n.Title == "" {
			continue
		}
		form := strings.ToLower(strings.TrimSpace(n.Form))
		if form != FormRaw && form != FormRedact {
			form = FormNarrate
		}
		if form == FormRaw && len(n.Never) > 0 {
			form = FormRedact
		}
		if form == FormRaw && flagged != nil && (flagged["*"] || anyMarker(markers, flagged)) {
			form = FormRedact
		}
		if form != FormNarrate && os.Getenv("SHMEM_LIVE_FORMS") == "written" && citesTool(ids, fresh, context) {
			// Tool output doesn't read on its own for a teammate who
			// wasn't there: such a moment ships as a written record.
			form = FormNarrate
		}
		var cont *Item
		if i, err := strconv.Atoi(strings.TrimPrefix(strings.ToUpper(n.Continues), "L")); err == nil && i >= 1 && i <= len(live) {
			c := live[i-1]
			if c.Target == target && c.DistilledID == "" {
				cont = &c
			}
		}
		if form != FormRaw && os.Getenv("SHMEM_LIVE_SLOW") == "async" {
			// A minted moment takes 5-30s (redaction or narration, then
			// the check). Hand it off so it doesn't hold this account's
			// live lane: the next turn's raw moments ship meanwhile.
			mu.Lock()
			ids = notIn(ids, sharedSources[target])
			if len(ids) > 0 {
				it := Item{ID: NewID(), Title: n.Title, Summary: n.Title, Rule: n.Rule, SourceIDs: ids, Target: target, Note: liveSlowNote}
				if added, err := ib.Add(it); err == nil && added {
					markShared(sharedSources, target, ids)
					nom := Nomination{Title: n.Title, Summary: n.Title, Rule: n.Rule, Form: form, Redact: n.Redact, SourceIDs: ids}
					go liveSlowShare(pub, mint, cfg, it, nom, form)
					tr.step("handed off %s %s", form, it.ID)
				}
			}
			mu.Unlock()
			continue
		}
		wg.Add(1)
		go func(n liveNom, ids []string, form, target string, cont *Item) {
			defer wg.Done()
			t := time.Now()
			mu.Lock()
			ids = notIn(ids, sharedSources[target])
			mu.Unlock()
			if len(ids) == 0 {
				return
			}
			nom := Nomination{Title: n.Title, Summary: n.Title, Rule: n.Rule, Form: form, Redact: n.Redact, SourceIDs: ids}
			it := Item{ID: NewID(), Title: n.Title, Summary: n.Title, Rule: n.Rule, SourceIDs: ids, Target: target, Note: "live"}
			if cont != nil {
				it = *cont
			}
			if form == FormRaw && spanChars(dbPath, ids) > maxRawChars {
				form = FormRedact
				nom.Form = form
			}
			if form == FormRaw && checkMode == "separate" {
				facts, _ := loadFacts(dbPath, ids)
				sig := CheckRaw(l, facts, n.Rule, target, cfg.aimedRulesFor(""), expandedNever(cfg, target))
				tr.step("check %s clean=%v", time.Since(t).Round(time.Millisecond), sig.Clean())
				if !sig.Clean() {
					form = FormRedact
					nom.Form = form
				}
			}
			shipIDs := ids
			if form != FormRaw {
				cont = nil // a minted moment is its own share
				it = Item{ID: NewID(), Title: n.Title, Summary: n.Title, Rule: n.Rule, SourceIDs: ids, Target: target, Note: "live"}
				mintID, title, used, err := mintShareable(pub, mint, dbPath, ids, nom, cfg, target, form)
				if err != nil {
					tr.step("mint failed: %v", err)
					return
				}
				facts, _ := loadFacts(dbPath, ids)
				minted, _ := loadFacts(dbPath, []string{mintID})
				if len(minted) == 0 {
					return
				}
				mt, mb := splitMinted(minted[0].Content, title)
				sig := CheckDraft(mint, facts, mt, mb, n.Rule, target, cfg.aimedRulesFor(""), expandedNever(cfg, target))
				tr.step("%s+check %s clean=%v", used, time.Since(t).Round(time.Millisecond), sig.Clean())
				if !sig.Clean() {
					_, _ = pub.Delete([]string{mintID})
					return
				}
				it.DistilledID, it.Title = mintID, title
				shipIDs = []string{mintID}
			}
			shareRes, err := pub.Share(shipIDs, target)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				tr.step("share failed: %v", err)
				return
			}
			if cont != nil {
				merged := unionIDs(cont.SourceIDs, ids)
				_ = ib.UpdateSpanDistilled(cont.ID, merged, "", cont.Title)
			} else {
				it.Status = StatusStaged
				if added, aerr := ib.Add(it); aerr != nil || !added {
					return
				}
				ib.SetStatus(it.ID, StatusAutoShared, it.DistilledID)
				if len(shareRes.FactIDs) > 0 {
					ib.SetPlaced(it.ID, shareRes.FactIDs[0])
				}
			}
			markShared(sharedSources, target, ids)
			res.AutoShared = append(res.AutoShared, AutoShare{ID: it.ID, Title: it.Title, Target: shareRes.Target, Rule: it.Rule, FactIDs: shipIDs})
			tr.step("shipped %s %s after %s", form, it.ID, time.Since(t).Round(time.Millisecond))
		}(n, ids, form, target, cont)
	}
	wg.Wait()
	res.Evaluated = len(fresh)
	advance()
	return res, tr, nil
}

func anyMarker(markers, flagged map[string]bool) bool {
	for m := range markers {
		if flagged[m] {
			return true
		}
	}
	return false
}

// classifyLive asks l which moments the fresh records hold.
func classifyLive(l llm.LLM, rules, never []Rule, live []Item, logTurns [][]types.Fact, fresh []types.Fact, partial bool) ([]liveNom, llm.Usage, error) {
	// The log is append-only, one block per turn, numbered from the
	// start of the session, so each call's log extends the last one's
	// and the provider's cache holds all but the newest turn.
	var log []string
	n := 0
	for i, turn := range logTurns {
		var b strings.Builder
		if i == 0 {
			b.WriteString("CONTEXT (earlier records):\n")
		}
		for _, f := range turn {
			n++
			fmt.Fprintf(&b, "[C%d] %s", n, distill.FormatFactsForDistill([]types.Fact{clipContext(f)}))
		}
		log = append(log, b.String())
	}
	var tail strings.Builder
	if len(live) > 0 {
		tail.WriteString("RECENTLY SHARED:\n")
		for i, it := range live {
			fmt.Fprintf(&tail, "- [L%d] %s (rule %s, target %s)\n", i+1, it.Title, it.Rule, it.Target)
		}
		tail.WriteString("\n")
	}
	tail.WriteString("NEW:\n" + liveFormat("N", fresh))

	prefix := livePrefix(rules, never, partial)
	var out string
	var usage llm.Usage
	var err error
	if pg, ok := l.(llm.PrefixedGenerator); ok && os.Getenv("SHMEM_LIVE_CACHE") != "off" {
		if len(log) > 0 {
			out, usage, err = pg.GenerateBlocks(prefix, log, tail.String())
		} else {
			out, usage, err = pg.GeneratePrefixed(prefix, tail.String())
		}
	} else {
		out, err = l.Generate(prefix + "\n\n" + strings.Join(log, "") + "\n" + tail.String())
	}
	if err != nil {
		return nil, usage, err
	}
	var noms []liveNom
	if s, e := strings.Index(out, "["), strings.LastIndex(out, "]"); s >= 0 && e > s {
		if jerr := json.Unmarshal([]byte(out[s:e+1]), &noms); jerr != nil {
			return nil, usage, fmt.Errorf("unparseable classifier answer: %w", jerr)
		}
	}
	return noms, usage, nil
}

// clipContext shortens an earlier record shown as context to
// SHMEM_LIVE_CONTEXT_CHARS (default 600; 0 keeps the distiller's 2,000):
// the classifier judges the new records, and earlier ones only need to
// say what led up to them.
func clipContext(f types.Fact) types.Fact {
	n := envInt("SHMEM_LIVE_CONTEXT_CHARS", 600)
	if n > 0 && len(f.Content) > n {
		f.Content = f.Content[:n] + " …[clipped]"
	}
	return f
}

// trimLog bounds the context log. A session log grows append-only (so
// the cache keeps hitting) until it passes SHMEM_LIVE_LOG_MAX records,
// then restarts from its last two turns; a window log keeps only the
// last nctx records.
func trimLog(log [][]string, nctx int) [][]string {
	total := 0
	for _, t := range log {
		total += len(t)
	}
	if os.Getenv("SHMEM_LIVE_LOG") == "window" {
		for len(log) > 1 && total-len(log[0]) >= nctx {
			total -= len(log[0])
			log = log[1:]
		}
		if total > nctx && len(log) == 1 {
			log = [][]string{log[0][len(log[0])-nctx:]}
		}
		return log
	}
	if total > envInt("SHMEM_LIVE_LOG_MAX", 120) && len(log) > 2 {
		log = log[len(log)-2:]
	}
	return log
}

// liveSlowNote marks a live moment whose minted form is still being made.
const liveSlowNote = "live: minting"

// OnLiveShared, when set, is told whenever the live path shares outside a
// LiveScan call (a handed-off minted moment).
var OnLiveShared func()

// liveSlowShare mints, checks and shares one handed-off live moment.
func liveSlowShare(pub sharing.Publisher, l llm.LLM, cfg RulesConfig, it Item, nom Nomination, form string) {
	t := time.Now()
	dbPath := pub.DBPath
	ib, err := Open(pub.Root)
	if err != nil {
		return
	}
	defer ib.Close()
	fail := func(why string) {
		ib.SetNote(it.ID, "live: held: "+why)
		log.Printf("shmem: live slow share %s for %s: held after %s: %s", it.ID, pub.ActorUser, time.Since(t).Round(time.Millisecond), why)
	}
	mintID, title, used, err := mintShareable(pub, l, dbPath, it.SourceIDs, nom, cfg, it.Target, form)
	if err != nil {
		fail("mint failed: " + err.Error())
		return
	}
	facts, _ := loadFacts(dbPath, it.SourceIDs)
	minted, _ := loadFacts(dbPath, []string{mintID})
	if len(minted) == 0 {
		fail("minted fact missing")
		return
	}
	mt, mb := splitMinted(minted[0].Content, title)
	sig := CheckDraft(l, facts, mt, mb, it.Rule, it.Target, cfg.aimedRulesFor(""), expandedNever(cfg, it.Target))
	if !sig.Clean() {
		_, _ = pub.Delete([]string{mintID})
		fail("check: " + sig.Reason)
		return
	}
	shareRes, err := pub.Share([]string{mintID}, it.Target)
	if err != nil {
		fail("share failed: " + err.Error())
		return
	}
	_ = ib.UpdateSpanDistilled(it.ID, it.SourceIDs, mintID, title)
	ib.SetStatus(it.ID, StatusAutoShared, mintID)
	ib.SetNote(it.ID, "live")
	if len(shareRes.FactIDs) > 0 {
		ib.SetPlaced(it.ID, shareRes.FactIDs[0])
	}
	if OnLiveShared != nil {
		OnLiveShared()
	}
	log.Printf("shmem: live slow share %s for %s: shipped %s (asked %s) after %s", it.ID, pub.ActorUser, used, form, time.Since(t).Round(time.Millisecond))
}

// citesTool reports whether any of ids is a tool record.
func citesTool(ids []string, sets ...[]types.Fact) bool {
	want := map[string]bool{}
	for _, id := range ids {
		want[id] = true
	}
	for _, facts := range sets {
		for _, f := range facts {
			if want[string(f.ID)] && f.Source == types.SourceTool {
				return true
			}
		}
	}
	return false
}
