//go:build windows

package ignore

import "sync"

var ruleFilesMu sync.Mutex

// lockRuleFiles serializes rule-file writes within the process.
func lockRuleFiles(string) func() {
	ruleFilesMu.Lock()
	return ruleFilesMu.Unlock
}
