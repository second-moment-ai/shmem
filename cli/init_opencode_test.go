package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// TestWriteOpenCodeMCPConfig_CorrectKeyNames verifies that the output JSON uses
// the keys OpenCode actually accepts: "plugin" (singular, not "plugins"),
// "environment" (not "env"), and command as an array.
func TestWriteOpenCodeMCPConfig_CorrectKeyNames(t *testing.T) {
	path := filepath.Join(t.TempDir(), "opencode.json")
	if err := writeOpenCodeMCPConfig(path, "shmem-mcp", false); err != nil {
		t.Fatalf("writeOpenCodeMCPConfig: %v", err)
	}

	data, _ := os.ReadFile(path)
	var cfg map[string]any
	if err := json.Unmarshal(data, &cfg); err != nil {
		t.Fatalf("parse: %v", err)
	}

	if _, ok := cfg["plugin"]; !ok {
		t.Error(`"plugin" key missing`)
	}
	if _, ok := cfg["plugins"]; ok {
		t.Error(`stale "plugins" (plural) key must not be written`)
	}

	mcp, _ := cfg["mcp"].(map[string]any)
	shmem, _ := mcp["shmem"].(map[string]any)

	if _, ok := shmem["environment"]; !ok {
		t.Error(`mcp.shmem."environment" key missing`)
	}
	if _, ok := shmem["env"]; ok {
		t.Error(`stale mcp.shmem."env" key must not be written`)
	}

	switch shmem["command"].(type) {
	case []any:
		// correct — JSON arrays unmarshal as []any
	case string:
		t.Error(`mcp.shmem."command" must be an array, got string`)
	default:
		t.Errorf(`mcp.shmem."command" unexpected type %T`, shmem["command"])
	}
}

// TestWriteOpenCodeMCPConfig_StripsStaleLegacyKeys verifies that re-running
// init on a config written by shmem ≤v0.2.23 removes the stale "plugins" and
// mcp.shmem."env" keys that cause OpenCode to reject the config.
func TestWriteOpenCodeMCPConfig_StripsStaleLegacyKeys(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "opencode.json")

	old := map[string]any{
		"plugins": []any{"shmem-opencode"},
		"mcp": map[string]any{
			"shmem": map[string]any{
				"command": "shmem-mcp",
				"enabled": true,
				"env":     map[string]any{"SHMEM_CALLER_AGENT": "opencode"},
				"type":    "local",
			},
		},
	}
	data, _ := json.MarshalIndent(old, "", "  ")
	os.WriteFile(path, data, 0600)

	if err := writeOpenCodeMCPConfig(path, "shmem-mcp", false); err != nil {
		t.Fatalf("writeOpenCodeMCPConfig: %v", err)
	}

	data, _ = os.ReadFile(path)
	var cfg map[string]any
	json.Unmarshal(data, &cfg)

	if _, ok := cfg["plugins"]; ok {
		t.Error(`stale "plugins" key not removed after migration`)
	}
	if _, ok := cfg["plugin"]; !ok {
		t.Error(`"plugin" key missing after migration`)
	}

	mcp, _ := cfg["mcp"].(map[string]any)
	shmem, _ := mcp["shmem"].(map[string]any)
	if _, ok := shmem["env"]; ok {
		t.Error(`stale mcp.shmem."env" key not removed after migration`)
	}
	if _, ok := shmem["environment"]; !ok {
		t.Error(`mcp.shmem."environment" missing after migration`)
	}
}

// TestWriteOpenCodeMCPConfig_Idempotent verifies that running init three times
// does not accumulate duplicate "shmem-opencode" entries in the plugin array.
func TestWriteOpenCodeMCPConfig_Idempotent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "opencode.json")
	for i := 0; i < 3; i++ {
		if err := writeOpenCodeMCPConfig(path, "shmem-mcp", false); err != nil {
			t.Fatalf("run %d: %v", i, err)
		}
	}

	data, _ := os.ReadFile(path)
	var cfg map[string]any
	json.Unmarshal(data, &cfg)

	plugins := openCodePluginsList(cfg)
	var count int
	for _, p := range plugins {
		if p == "shmem-opencode" {
			count++
		}
	}
	if count != 1 {
		t.Errorf("expected 1 shmem-opencode entry after 3 inits, got %d: %v", count, plugins)
	}
}

// TestWriteOpenCodeMCPConfig_PreservesUnrelatedKeys verifies that other
// top-level config keys (e.g. "$schema", "keybindings") survive a merge.
func TestWriteOpenCodeMCPConfig_PreservesUnrelatedKeys(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "opencode.json")

	existing := map[string]any{
		"$schema":     "https://opencode.ai/config.json",
		"keybindings": map[string]any{"submit": "ctrl+enter"},
		"mcp":         map[string]any{},
	}
	data, _ := json.MarshalIndent(existing, "", "  ")
	os.WriteFile(path, data, 0600)

	if err := writeOpenCodeMCPConfig(path, "shmem-mcp", false); err != nil {
		t.Fatalf("writeOpenCodeMCPConfig: %v", err)
	}

	data, _ = os.ReadFile(path)
	var cfg map[string]any
	json.Unmarshal(data, &cfg)

	if cfg["$schema"] != "https://opencode.ai/config.json" {
		t.Errorf(`"$schema" lost: %v`, cfg["$schema"])
	}
	kb, _ := cfg["keybindings"].(map[string]any)
	if kb["submit"] != "ctrl+enter" {
		t.Errorf(`"keybindings.submit" lost: %v`, cfg["keybindings"])
	}
}

// TestWriteOpenCodeMCPConfig_PreservesExistingPlugins verifies that other
// plugins in the "plugin" array survive a merge.
func TestWriteOpenCodeMCPConfig_PreservesExistingPlugins(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "opencode.json")

	existing := map[string]any{
		"plugin": []any{"some-other-plugin"},
		"mcp":    map[string]any{},
	}
	data, _ := json.MarshalIndent(existing, "", "  ")
	os.WriteFile(path, data, 0600)

	if err := writeOpenCodeMCPConfig(path, "shmem-mcp", false); err != nil {
		t.Fatalf("writeOpenCodeMCPConfig: %v", err)
	}

	data, _ = os.ReadFile(path)
	var cfg map[string]any
	json.Unmarshal(data, &cfg)

	found := map[string]bool{}
	for _, p := range openCodePluginsList(cfg) {
		found[p] = true
	}
	if !found["some-other-plugin"] {
		t.Error("pre-existing plugin entry lost")
	}
	if !found["shmem-opencode"] {
		t.Error("shmem-opencode not added")
	}
}

// TestWriteOpenCodeMCPConfig_RefusesToOverwriteMalformed verifies that a
// config file that cannot be parsed is rejected rather than silently overwritten.
func TestWriteOpenCodeMCPConfig_RefusesToOverwriteMalformed(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "opencode.json")
	os.WriteFile(path, []byte("{not valid json"), 0600)

	err := writeOpenCodeMCPConfig(path, "shmem-mcp", false)
	if err == nil {
		t.Fatal("expected error on malformed config, got nil")
	}
}

// openCodePluginsList returns the config's string plugin entries.
func openCodePluginsList(config map[string]any) []string {
	raw, ok := config["plugin"]
	if !ok {
		return nil
	}
	switch v := raw.(type) {
	case []string:
		return v
	case []any:
		out := make([]string, 0, len(v))
		for _, item := range v {
			if s, ok := item.(string); ok {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

// stubPluginPublished makes openCodePluginSpec see the given versions on npm
// and nothing else, and restores the network check and binaryVersion after.
func stubPluginPublished(t *testing.T, binary string, published ...string) {
	t.Helper()
	oldCheck, oldVersion := openCodePluginPublished, binaryVersion
	t.Cleanup(func() { openCodePluginPublished, binaryVersion = oldCheck, oldVersion })
	openCodePluginPublished = func(v string) bool {
		for _, p := range published {
			if p == v {
				return true
			}
		}
		return false
	}
	binaryVersion = binary
}

func TestOpenCodePluginSpec(t *testing.T) {
	stubPluginPublished(t, "", "0.3.29")
	for v, want := range map[string]string{
		"0.3.29":            "shmem-opencode@0.3.29",
		"0.3.30":            "shmem-opencode", // not on npm yet
		"dev":               "shmem-opencode",
		"":                  "shmem-opencode",
		"0.3.29-4-gabc1234": "shmem-opencode",
		"0.3.29-dirty":      "shmem-opencode",
		"0.3.29-rc.1":       "shmem-opencode",
	} {
		if got := openCodePluginSpec(nil, v); got != want {
			t.Errorf("openCodePluginSpec(%q) = %q, want %q", v, got, want)
		}
	}
}

// When npm can't confirm a version, an existing pin is kept rather than
// swapped for the bare name, which would bring back OpenCode's stale cache.
func TestOpenCodePluginSpec_KeepsPinWhenUnconfirmed(t *testing.T) {
	stubPluginPublished(t, "")
	for _, tc := range []struct {
		plugins []any
		want    string
	}{
		{[]any{"other", "shmem-opencode@0.3.28"}, "shmem-opencode@0.3.28"},
		{[]any{"shmem-opencode@latest"}, "shmem-opencode"},
		{[]any{"shmem-opencode"}, "shmem-opencode"},
		{nil, "shmem-opencode"},
	} {
		config := map[string]any{"plugin": tc.plugins}
		if got := openCodePluginSpec(config, "0.3.29"); got != tc.want {
			t.Errorf("plugins %v: spec = %q, want %q", tc.plugins, got, tc.want)
		}
	}
}

func TestSetOpenCodePlugin(t *testing.T) {
	tuple := []any{"other-with-options", map[string]any{"x": 1.0}}
	for name, tc := range map[string]struct{ in, want []any }{
		"absent":     {nil, []any{"shmem-opencode@0.3.29"}},
		"bare":       {[]any{"a", "shmem-opencode", "b"}, []any{"a", "shmem-opencode@0.3.29", "b"}},
		"latest":     {[]any{"shmem-opencode@latest"}, []any{"shmem-opencode@0.3.29"}},
		"older":      {[]any{"shmem-opencode@0.3.27", "b"}, []any{"shmem-opencode@0.3.29", "b"}},
		"duplicates": {[]any{"shmem-opencode", "a", "shmem-opencode@0.3.28"}, []any{"shmem-opencode@0.3.29", "a"}},
		"lookalike":  {[]any{"shmem-opencode-extra"}, []any{"shmem-opencode-extra", "shmem-opencode@0.3.29"}},
		"tuple":      {[]any{tuple, "shmem-opencode"}, []any{tuple, "shmem-opencode@0.3.29"}},
		// A local checkout of the plugin is kept, and no npm copy is added
		// beside it, which would load the plugin twice.
		"local":           {[]any{"a", "file:///src/shmem/packages/shmem-opencode"}, []any{"a", "file:///src/shmem/packages/shmem-opencode"}},
		"local index.ts":  {[]any{"file:///src/shmem-opencode/index.ts"}, []any{"file:///src/shmem-opencode/index.ts"}},
		"local and npm":   {[]any{"shmem-opencode", "file:///src/shmem-opencode/", "b"}, []any{"file:///src/shmem-opencode/", "b"}},
		"local lookalike": {[]any{"file:///src/shmem-opencode-extra"}, []any{"file:///src/shmem-opencode-extra", "shmem-opencode@0.3.29"}},
	} {
		config := map[string]any{}
		if tc.in != nil {
			config["plugin"] = tc.in
		}
		setOpenCodePlugin(config, "shmem-opencode@0.3.29")
		if !reflect.DeepEqual(config["plugin"], tc.want) {
			t.Errorf("%s: plugin = %v, want %v", name, config["plugin"], tc.want)
		}
	}
}

// A release build pins the plugin to its own version, replacing the bare
// entry earlier versions wrote.
func TestWriteOpenCodeMCPConfig_PinsReleaseVersion(t *testing.T) {
	stubPluginPublished(t, "v0.3.29 (abc1234)", "0.3.29")
	path := filepath.Join(t.TempDir(), "opencode.json")
	os.WriteFile(path, []byte(`{"plugin": ["shmem-opencode", "other"]}`), 0600)

	if err := writeOpenCodeMCPConfig(path, "shmem-mcp", true); err != nil {
		t.Fatalf("writeOpenCodeMCPConfig: %v", err)
	}
	data, _ := os.ReadFile(path)
	var cfg map[string]any
	json.Unmarshal(data, &cfg)
	if got, want := openCodePluginsList(cfg), []string{"shmem-opencode@0.3.29", "other"}; !reflect.DeepEqual(got, want) {
		t.Errorf("plugin = %v, want %v", got, want)
	}
}

func TestRefreshOpenCodePlugin(t *testing.T) {
	stubPluginPublished(t, "", "0.3.29")
	xdg := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", xdg)
	path := filepath.Join(xdg, "opencode", "opencode.json")

	// No config: nothing to do.
	if _, changed, err := refreshOpenCodePlugin("0.3.29"); err != nil || changed {
		t.Fatalf("no config: changed=%v err=%v", changed, err)
	}

	os.MkdirAll(filepath.Dir(path), 0700)
	write := func(s string) { os.WriteFile(path, []byte(s), 0600) }
	plugins := func() []string {
		data, _ := os.ReadFile(path)
		var cfg map[string]any
		json.Unmarshal(data, &cfg)
		return openCodePluginsList(cfg)
	}

	// A config without shmem's plugin is left alone, without asking npm.
	write(`{"plugin": ["other"]}`)
	asked := false
	check := openCodePluginPublished
	openCodePluginPublished = func(v string) bool { asked = true; return check(v) }
	if _, changed, err := refreshOpenCodePlugin("0.3.29"); err != nil || changed || asked {
		t.Fatalf("no shmem entry: changed=%v err=%v asked npm=%v", changed, err, asked)
	}
	openCodePluginPublished = check

	// A bare entry from an older install is pinned.
	write(`{"plugin": ["shmem-opencode", "other"], "theme": "x"}`)
	got, changed, err := refreshOpenCodePlugin("0.3.29")
	if err != nil || !changed || got != path {
		t.Fatalf("bare entry: path=%q changed=%v err=%v", got, changed, err)
	}
	if want := []string{"shmem-opencode@0.3.29", "other"}; !reflect.DeepEqual(plugins(), want) {
		t.Errorf("plugin = %v, want %v", plugins(), want)
	}

	// Already current: the file isn't rewritten.
	if _, changed, err := refreshOpenCodePlugin("0.3.29"); err != nil || changed {
		t.Fatalf("current: changed=%v err=%v", changed, err)
	}

	// A version whose plugin isn't on npm keeps the existing pin rather than
	// pinning OpenCode to a package it can't install.
	if _, changed, err := refreshOpenCodePlugin("0.3.30"); err != nil || changed {
		t.Fatalf("unpublished: changed=%v err=%v", changed, err)
	}
	if want := []string{"shmem-opencode@0.3.29", "other"}; !reflect.DeepEqual(plugins(), want) {
		t.Errorf("plugin = %v, want %v", plugins(), want)
	}

	// A local checkout of the plugin stays; an npm entry beside it, as an
	// upgrade or install could add, is dropped without asking npm.
	write(`{"plugin": ["file:///src/shmem-opencode", "shmem-opencode", "other"]}`)
	asked = false
	openCodePluginPublished = func(v string) bool { asked = true; return check(v) }
	if _, changed, err := refreshOpenCodePlugin("0.3.29"); err != nil || !changed || asked {
		t.Fatalf("local and npm: changed=%v err=%v asked npm=%v", changed, err, asked)
	}
	openCodePluginPublished = check
	if want := []string{"file:///src/shmem-opencode", "other"}; !reflect.DeepEqual(plugins(), want) {
		t.Errorf("plugin = %v, want %v", plugins(), want)
	}
	if _, changed, err := refreshOpenCodePlugin("0.3.29"); err != nil || changed {
		t.Fatalf("local only: changed=%v err=%v", changed, err)
	}

	// A config that can't be parsed is reported with the entry to set by
	// hand, not overwritten; one that doesn't mention shmem is ignored.
	write(`{"plugin": ["shmem-opencode"], // mine
}`)
	if _, _, err := refreshOpenCodePlugin("0.3.29"); err == nil || !strings.Contains(err.Error(), `"shmem-opencode@0.3.29"`) {
		t.Errorf("commented config: err = %v, want a hint naming the pinned entry", err)
	}
	write(`{not json`)
	if _, changed, err := refreshOpenCodePlugin("0.3.29"); err != nil || changed {
		t.Errorf("unparseable config without shmem: changed=%v err=%v", changed, err)
	}
	// One that loads the plugin from a local checkout needs nothing; one
	// that also has the npm entry is told to drop that, not to pin it.
	write(`{"plugin": ["file:///src/shmem-opencode"], // mine
}`)
	if _, changed, err := refreshOpenCodePlugin("0.3.29"); err != nil || changed {
		t.Errorf("commented config, local entry: changed=%v err=%v", changed, err)
	}
	write(`{"plugin": ["file:///src/shmem-opencode/index.ts", "shmem-opencode@0.3.28"], // mine
}`)
	if _, _, err := refreshOpenCodePlugin("0.3.29"); err == nil || !strings.Contains(err.Error(), "remove the npm") {
		t.Errorf("commented config, local and npm: err = %v, want a hint to remove the npm entry", err)
	}

	// opencode.jsonc is checked too.
	os.Remove(path)
	jsonc := filepath.Join(xdg, "opencode", "opencode.jsonc")
	os.WriteFile(jsonc, []byte(`{
  // plugins
  "plugin": ["shmem-opencode"],
}`), 0600)
	if got, _, err := refreshOpenCodePlugin("0.3.29"); got != jsonc || err == nil {
		t.Errorf("jsonc: path=%q err=%v, want a hint for %s", got, err, jsonc)
	}
}

// TestWriteOpenCodeMCPConfig_WritesPrimer verifies that install writes the
// memory primer beside opencode.json and lists it under "instructions"
// exactly once, keeping the user's own instructions entries.
func TestWriteOpenCodeMCPConfig_WritesPrimer(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "opencode.json")
	if err := os.WriteFile(path, []byte(`{"instructions":["docs/rules.md"]}`), 0600); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := writeOpenCodeMCPConfig(path, "shmem-mcp", true); err != nil {
			t.Fatalf("writeOpenCodeMCPConfig: %v", err)
		}
	}

	primer := filepath.Join(dir, openCodePrimerFile)
	got, err := os.ReadFile(primer)
	if err != nil {
		t.Fatalf("primer not written: %v", err)
	}
	if string(got) != claudeMDSnippet {
		t.Errorf("primer content is not the MCP memory snippet")
	}

	data, _ := os.ReadFile(path)
	var cfg map[string]any
	if err := json.Unmarshal(data, &cfg); err != nil {
		t.Fatalf("parse: %v", err)
	}
	want := []any{"docs/rules.md", primer}
	if !reflect.DeepEqual(cfg["instructions"], want) {
		t.Errorf("instructions = %v, want %v", cfg["instructions"], want)
	}
}

// TestAddOpenCodeInstruction_StringValue keeps a single-string
// "instructions" value and adds the primer beside it.
func TestAddOpenCodeInstruction_StringValue(t *testing.T) {
	cfg := map[string]any{"instructions": "rules.md"}
	addOpenCodeInstruction(cfg, "/x/shmem.md")
	want := []any{"rules.md", "/x/shmem.md"}
	if !reflect.DeepEqual(cfg["instructions"], want) {
		t.Errorf("instructions = %v, want %v", cfg["instructions"], want)
	}
}
