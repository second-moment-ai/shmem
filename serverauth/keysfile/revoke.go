package keysfile

import (
	"errors"
	"fmt"
	"os"
	"time"
)

// RevokeUser revokes every key in the file at path that belongs to
// user, and returns how many it revoked. Hashed keys are marked revoked;
// plaintext keys are converted to hashed entries marked revoked, so the
// token leaves the file. Entries are kept rather than dropped: a file
// left with no entries is taken by a running server for a bad edit and
// its previous keys, the revoked ones included, stay in force.
//
// The rewrite is atomic (Save), and is refused if the file changed
// while this ran. A missing file revokes nothing.
func RevokeUser(path, user string, now time.Time) (int, error) {
	before, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	f, err := Load(path)
	if err != nil || f == nil {
		return 0, err
	}
	now = now.UTC().Truncate(time.Second)
	if f.HashedKeys == nil {
		f.HashedKeys = map[string]HashedEntry{}
	}
	n := 0
	for id, h := range f.HashedKeys {
		if h.User == user && h.Revoked == nil {
			h.Revoked = &now
			f.HashedKeys[id] = h
			n++
		}
	}
	for tok, e := range f.Keys {
		if e.User != user {
			continue
		}
		id, err := FreshID(f)
		if err != nil {
			return 0, err
		}
		f.HashedKeys[id] = HashedEntry{
			SHA256: HashToken(tok), User: e.User, Agent: e.Agent, Root: e.Root,
			Label: "revoked plaintext key", Revoked: &now,
		}
		delete(f.Keys, tok)
		n++
	}
	if n == 0 {
		return 0, nil
	}
	after, err := os.Stat(path)
	if err != nil {
		return 0, err
	}
	if !after.ModTime().Equal(before.ModTime()) || after.Size() != before.Size() {
		return 0, fmt.Errorf("%s changed while revoking %s's keys; nothing was written, run it again", path, user)
	}
	if err := Save(path, f); err != nil {
		return 0, err
	}
	return n, nil
}

// FreshID returns a key id not yet used in f.
func FreshID(f *File) (string, error) {
	for {
		id, err := NewID()
		if err != nil {
			return "", err
		}
		if _, taken := f.HashedKeys[id]; !taken {
			return id, nil
		}
	}
}
