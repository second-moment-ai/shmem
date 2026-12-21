package accountdelete

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// pendingFile is PendingName's contents: the deletions Execute started
// and has not finished, by account. A fresh Plan reads it, because the
// keys and sign-ins that otherwise lead to an account's roots are the
// first things Execute removes.
type pendingFile struct {
	Accounts map[string]pendingEntry `json:"accounts"`
}

type pendingEntry struct {
	SignIns []string `json:"sign_ins,omitempty"`
	Roots   []string `json:"roots,omitempty"`
	Owned   []string `json:"groups_owned,omitempty"`
}

func (s Server) pendingPath() string { return filepath.Join(s.Root, PendingName) }

func (s Server) loadPending() (pendingFile, error) {
	pf := pendingFile{Accounts: map[string]pendingEntry{}}
	data, err := os.ReadFile(s.pendingPath())
	if errors.Is(err, fs.ErrNotExist) {
		return pf, nil
	}
	if err != nil {
		return pf, fmt.Errorf("read %s: %w", PendingName, err)
	}
	if err := json.Unmarshal(data, &pf); err != nil {
		return pf, fmt.Errorf("read %s: %w", PendingName, err)
	}
	if pf.Accounts == nil {
		pf.Accounts = map[string]pendingEntry{}
	}
	return pf, nil
}

// byEmail finds the account a pending deletion recorded email for.
func (pf pendingFile) byEmail(email string) (string, bool) {
	email = strings.TrimSpace(email)
	for user, e := range pf.Accounts {
		for _, s := range e.SignIns {
			if strings.EqualFold(s, email) {
				return user, true
			}
		}
	}
	return "", false
}

// recordPending adds p to the pending deletions before Execute changes
// anything, merged with what an earlier run recorded.
func (s Server) recordPending(p Plan) error {
	pf, err := s.loadPending()
	if err != nil {
		return err
	}
	e := pf.Accounts[p.Account]
	roots := make([]string, 0, len(p.Roots))
	for _, r := range p.Roots {
		roots = append(roots, r.Path)
	}
	e.SignIns = union(e.SignIns, p.SignIns)
	e.Roots = union(e.Roots, roots)
	e.Owned = union(e.Owned, p.Groups.Owned)
	pf.Accounts[p.Account] = e
	return s.savePending(pf)
}

// clearPending removes account from the pending deletions once Execute
// has finished it.
func (s Server) clearPending(account string) error {
	pf, err := s.loadPending()
	if err != nil {
		return err
	}
	if _, ok := pf.Accounts[account]; !ok {
		return nil
	}
	delete(pf.Accounts, account)
	if len(pf.Accounts) == 0 {
		if err := os.Remove(s.pendingPath()); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("clear %s: %w", PendingName, err)
		}
		return nil
	}
	return s.savePending(pf)
}

func (s Server) savePending(pf pendingFile) error {
	data, err := json.MarshalIndent(pf, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(s.Root, PendingName+".*")
	if err != nil {
		return fmt.Errorf("record pending deletion: %w", err)
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(append(data, '\n')); err != nil {
		tmp.Close()
		return fmt.Errorf("record pending deletion: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return fmt.Errorf("record pending deletion: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("record pending deletion: %w", err)
	}
	if err := os.Rename(tmp.Name(), s.pendingPath()); err != nil {
		return fmt.Errorf("record pending deletion: %w", err)
	}
	return nil
}
