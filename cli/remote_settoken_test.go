package cli

import (
	"context"
	"io"
	"strings"
	"testing"

	"github.com/second-moment-ai/shmem/internal/remotes"
	shsync "github.com/second-moment-ai/shmem/internal/sync"
	"github.com/second-moment-ai/shmem/serverauth/keysfile"
)

func TestSetToken_SameAccountRotates(t *testing.T) {
	base := loginServer(t, nil, map[string]keysfile.Entry{
		"sk-carol-1": {User: "carol", Root: "/data/carol"},
		"sk-carol-2": {User: "carol", Root: "/data/carol"},
	})
	if err := runLogin(context.Background(), loginOptions{Server: base + "/mcp", Token: "sk-carol-1"}); err != nil {
		t.Fatal(err)
	}
	if err := runSetToken(context.Background(), io.Discard, "origin", "sk-carol-2", false); err != nil {
		t.Fatalf("set-token, same account: %v", err)
	}
	if r := defaultRemote(t); r.Token != "sk-carol-2" {
		t.Errorf("token = %q, want sk-carol-2", r.Token)
	}
	if got := shsync.CachedAccount(""); got != "carol" {
		t.Errorf("cached account = %q, want carol", got)
	}
}

func TestSetToken_RejectedTokenChangesNothing(t *testing.T) {
	base := loginServer(t, nil, map[string]keysfile.Entry{"sk-carol": {User: "carol", Root: t.TempDir()}})
	if err := runLogin(context.Background(), loginOptions{Server: base + "/mcp", Token: "sk-carol"}); err != nil {
		t.Fatal(err)
	}
	err := runSetToken(context.Background(), io.Discard, "origin", "sk-unknown", false)
	if err == nil || !strings.Contains(err.Error(), "Nothing changed") {
		t.Fatalf("rejected token: %v", err)
	}
	if r := defaultRemote(t); r.Token != "sk-carol" {
		t.Errorf("token changed to %q", r.Token)
	}
}

func TestSetToken_AccountSwitchNeedsFlag(t *testing.T) {
	base := loginServer(t, nil, map[string]keysfile.Entry{
		"sk-carol": {User: "carol", Root: t.TempDir()},
		"sk-erin":  {User: "erin", Root: t.TempDir()},
	})
	if err := runLogin(context.Background(), loginOptions{Server: base + "/mcp", Token: "sk-carol"}); err != nil {
		t.Fatal(err)
	}
	err := runSetToken(context.Background(), io.Discard, "origin", "sk-erin", false)
	if err == nil || !strings.Contains(err.Error(), "--switch-account") {
		t.Fatalf("switch without flag: %v", err)
	}
	if r := defaultRemote(t); r.Token != "sk-carol" {
		t.Errorf("token changed to %q", r.Token)
	}
	if err := runSetToken(context.Background(), io.Discard, "origin", "sk-erin", true); err != nil {
		t.Fatalf("switch with flag: %v", err)
	}
	if got := shsync.CachedAccount(""); got != "erin" {
		t.Errorf("cached account = %q, want erin", got)
	}
}

func TestSetToken_UnknownRemote(t *testing.T) {
	loginServer(t, nil, nil)
	if err := runSetToken(context.Background(), io.Discard, "nope", "sk-x", false); err == nil || !strings.Contains(err.Error(), remotes.ErrNotFound.Error()) {
		t.Errorf("unknown remote: %v", err)
	}
}
