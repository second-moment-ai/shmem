package remotes

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
)

// Which servers answer this machine's questions, by URL, is kept in
// answers.json and not in remotes.json: a shmem from before the setting,
// still running after an upgrade, rewrites remotes.json when it renews a
// session, and would drop a field it doesn't know.
const (
	answersFile = "answers.json"

	// answersOffered: the server offered to at the last sign-in. The next
	// sign-in records what it offers then.
	answersOffered = "offered"
	// answersChosen: the person chose it (`shmem install --provider
	// account`), which outlives new sign-ins.
	answersChosen = "chosen"
)

type answerers struct {
	Servers map[string]string `json:"servers"`
}

func answersPath() string { return filepath.Join(shmemRoot(), answersFile) }

// loadAnswerers reads answers.json. A missing or unreadable file is empty.
func loadAnswerers() answerers {
	var a answerers
	if data, err := os.ReadFile(answersPath()); err == nil {
		_ = json.Unmarshal(data, &a)
	}
	if a.Servers == nil {
		a.Servers = map[string]string{}
	}
	return a
}

// recordOffer records whether the server at url offered to answer, at a
// sign-in to it. The caller holds the file lock.
func recordOffer(url string, offered bool) error {
	a := loadAnswerers()
	was := a.Servers[url]
	switch {
	case was == answersChosen, offered == (was == answersOffered):
		return nil
	case offered:
		a.Servers[url] = answersOffered
	default:
		delete(a.Servers, url)
	}
	return writeJSON(answersPath(), a)
}

// ChooseAnswers has the named remote answer this machine's questions,
// whether or not it offers to, until the person picks an LLM.
func ChooseAnswers(name string) error {
	return withLock(func() error {
		s, err := Load()
		if err != nil {
			return err
		}
		r, exists := s.Remotes[name]
		if !exists {
			return fmt.Errorf("%w: %q", ErrNotFound, name)
		}
		a := loadAnswerers()
		a.Servers[r.URL] = answersChosen
		return writeJSON(answersPath(), a)
	})
}
