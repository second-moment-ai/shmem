package cli

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/second-moment-ai/shmem/internal/loginflow"
)

// login's --upload values.
const (
	uploadAsk  = "ask"
	uploadAll  = "all"
	uploadNone = "none"
)

// checkUploadFlags rejects --upload values login doesn't know, and
// --upload-project alongside an --upload answer it contradicts.
func checkUploadFlags(o loginOptions) error {
	switch o.Upload {
	case "", uploadAsk, uploadAll, uploadNone:
	default:
		return fmt.Errorf("--upload takes ask, all or none, not %q", o.Upload)
	}
	if len(o.UploadProjects) > 0 && (o.Upload == uploadAll || o.Upload == uploadNone) {
		return fmt.Errorf("--upload-project picks the projects to upload, so it can't go with --upload %s", o.Upload)
	}
	return nil
}

// loginUploadInteractive reports whether login can ask what to upload;
// a var so tests choose.
var loginUploadInteractive = isInteractive

// chooseUpload decides what a first sync uploads of the memory already
// on this machine (loginflow.Upload): what the flags say, else what the
// person answers. With no terminal to ask on, nothing uploads.
func chooseUpload(ctx context.Context, res *loginflow.Result, o loginOptions) loginflow.Upload {
	if !res.OffersUpload() {
		return loginflow.Upload{}
	}
	switch o.Upload {
	case uploadAll:
		return loginflow.Upload{All: true}
	case uploadNone:
		return loginflow.Upload{}
	}
	local, total, err := loginflow.LocalProjects(res.Account)
	if err != nil {
		fmt.Fprintf(os.Stderr, "warning: couldn't list this machine's memories by project: %v\n", err)
	}
	if len(o.UploadProjects) > 0 {
		if err != nil {
			// Nothing to check the names against; push --all leaves
			// out what isn't there.
			return loginflow.Upload{Projects: o.UploadProjects}
		}
		var known []string
		for _, p := range o.UploadProjects {
			if !hasProject(local, p) {
				fmt.Fprintf(os.Stderr, "warning: no memory on this machine is in project %q; skipping it\n", p)
			} else if !containsString(known, p) {
				known = append(known, p)
			}
		}
		return loginflow.Upload{Projects: known}
	}
	if err == nil && total == 0 {
		return loginflow.Upload{}
	}
	if !loginUploadInteractive() {
		if err == nil {
			fmt.Println()
			fmt.Println(loginflow.UploadQuestionText(local, total, res.Host, false))
		}
		fmt.Println("Nothing uploaded: there's no terminal to ask on.")
		fmt.Println()
		return loginflow.Upload{}
	}

	defer fmt.Println()
	fmt.Println()
	if err == nil {
		fmt.Println(loginflow.UploadQuestionText(local, total, res.Host, true))
	}
	fmt.Println()
	fmt.Println("  a  upload all of it")
	fmt.Println("  n  upload none of it; keep it on this machine only")
	if len(local) > 0 {
		fmt.Println("  p  pick the projects to upload")
		fmt.Print("Upload? [a/N/p]: ")
	} else {
		fmt.Print("Upload? [a/N]: ")
	}
	line, ok := readAnswer(ctx)
	if !ok {
		return loginflow.Upload{}
	}
	switch strings.ToLower(strings.TrimSpace(line)) {
	case "a", "all":
		return loginflow.Upload{All: true}
	case "p", "pick":
		if len(local) > 0 {
			break
		}
		fallthrough
	default:
		return loginflow.Upload{}
	}
	fmt.Print("Projects to upload (numbers or names, separated by commas): ")
	line, ok = readAnswer(ctx)
	if !ok {
		return loginflow.Upload{}
	}
	return loginflow.Upload{Projects: pickProjects(line, local)}
}

// readAnswer reads one line typed at a question; false on Ctrl-C or
// the end of input.
func readAnswer(ctx context.Context) (string, bool) {
	select {
	case <-ctx.Done():
		fmt.Println()
		return "", false
	case line, ok := <-inputLines():
		return line, ok
	}
}

// pickProjects resolves an answer of list numbers or project names
// against local, in the order given and without repeats. What it can't
// resolve is said and skipped.
func pickProjects(answer string, local []loginflow.ProjectCount) []string {
	var out []string
	for _, tok := range strings.FieldsFunc(answer, func(r rune) bool { return r == ',' || r == ' ' || r == '\t' }) {
		name := ""
		if n, err := strconv.Atoi(tok); err == nil && n >= 1 && n <= len(local) {
			name = local[n-1].Name
		} else if hasProject(local, tok) {
			name = tok
		}
		if name == "" {
			fmt.Printf("  no project %q here; skipping it\n", tok)
			continue
		}
		if !containsString(out, name) {
			out = append(out, name)
		}
	}
	return out
}

func hasProject(local []loginflow.ProjectCount, name string) bool {
	for _, p := range local {
		if p.Name == name {
			return true
		}
	}
	return false
}

func containsString(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}
