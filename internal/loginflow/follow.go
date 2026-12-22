package loginflow

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/second-moment-ai/shmem/internal/login"
)

// A server that names an account service (login.Plan.AccountService)
// isn't signed in to directly: the sign-in is for the account service,
// which says which server the account lives on, and the same sign-in
// then yields a token for that server.
//
// Going where a server says could send this machine's memory anywhere,
// so the person is asked before leaving the named server's own site
// (login.SameSite), and before syncing moves off the server this
// machine uses now.

// FollowFlag is the CLI flag that answers yes to a FollowQuestion.
const FollowFlag = "--follow-server"

// provisionWait and provisionPoll bound the wait for an account that
// is being set up. Vars so tests can shorten them.
var (
	provisionWait = time.Minute
	provisionPoll = 2 * time.Second
)

// FollowQuestion is asked before this machine goes somewhere the named
// server sent it that isn't part of the same site.
func FollowQuestion(named, what, sentTo string) *Question {
	from, to := login.HostOf(named), login.HostOf(sentTo)
	return &Question{
		Text: fmt.Sprintf("%s says %s is %s, which is a different site.\n"+
			"Going on signs in there, and this machine's memory can sync with it. Continue only if you expected this.", from, what, to),
		Prompt:  "Continue?",
		CLIFlag: FollowFlag,
		NoText: fmt.Sprintf("Stopped: nothing changed on this machine. If %s is right: shmem login --remote %s %s",
			to, named, FollowFlag),
	}
}

// AccountServiceQuestion is the question to ask before signing in for
// plan's account service, or nil when it is part of the named server's
// site (or there is none).
func AccountServiceQuestion(plan *login.Plan) *Question {
	if plan.AccountService == "" || login.SameSite(plan.MCPURL, plan.AccountService) {
		return nil
	}
	return FollowQuestion(plan.MCPURL, "its account service", plan.AccountService)
}

// OtherClientError means the account lives on a server that signs in
// with a different client than the one named, so the sign-in just made
// can't yield a token for it: sign in again, naming Server.
type OtherClientError struct{ Server string }

func (e *OtherClientError) Error() string {
	return fmt.Sprintf("your account lives on %s, which needs its own sign-in: shmem login --remote %s", login.HostOf(e.Server), e.Server)
}

// FollowOptions are the answers already given.
type FollowOptions struct {
	Follow       bool // yes to leaving the named server's site
	SwitchServer bool // yes to moving syncing to another server
	// Agreed is a server the person already agreed to move syncing to
	// in this login, if any.
	Agreed string
	// Wait bounds the wait for an account that is being set up; zero
	// means a minute.
	Wait time.Duration
	// Resumable keeps the sign-in's session when the wait runs out
	// (SettingUpError), for a caller that calls Follow again with the
	// same grant.
	Resumable bool
	// Ask puts a question to the person: nil on a yes.
	Ask func(*Question) error
}

// Follow finishes a sign-in made for plan's account service: it asks
// the service where the account lives and trades the sign-in for a
// token for that server. It returns that server's plan and grant. On
// any error the sign-in's session is ended and nothing has changed.
//
// When the account service isn't answering and this machine already
// syncs with the named server, it stays there, with a note on warn.
func Follow(ctx context.Context, t *Target, plan *login.Plan, g *login.Grant, o FollowOptions, warn io.Writer) (*login.Plan, *login.Grant, error) {
	dest, ng, err := follow(ctx, t, plan, g, o, warn)
	var settingUp *SettingUpError
	if o.Resumable && errors.As(err, &settingUp) {
		return nil, nil, err
	}
	if err != nil {
		// With no expiry the session is ended with a token renewed for
		// the named server, whose logout endpoint takes no other.
		EndSession(context.WithoutCancel(ctx), RemoteFor(t.Name, plan, &login.Grant{RefreshToken: g.RefreshToken}), warn)
		return nil, nil, err
	}
	return dest, ng, nil
}

func follow(ctx context.Context, t *Target, plan *login.Plan, g *login.Grant, o FollowOptions, warn io.Writer) (*login.Plan, *login.Grant, error) {
	mcpURL, err := locate(ctx, plan, g, o.Wait)
	var down *login.UnavailableError
	switch {
	case errors.As(err, &down) && t.HasRemote && SameServer(t.Current.URL, plan.MCPURL):
		fmt.Fprintf(warn, "note: %v, so this machine stays on %s. If your account has moved, run shmem login again later.\n", err, login.HostOf(plan.MCPURL))
		mcpURL = plan.MCPURL
	case errors.As(err, &down):
		return nil, nil, fmt.Errorf("%w, and this machine has not signed in to %s before, so it can't tell where your account lives.\nNothing changed; try again in a few minutes", err, login.HostOf(plan.MCPURL))
	case err != nil:
		return nil, nil, err
	}

	if err := login.CheckSent(plan.MCPURL, mcpURL); err != nil {
		return nil, nil, fmt.Errorf("the account service at %s named a server this machine won't use: %w", login.HostOf(plan.AccountService), err)
	}
	if !login.SameSite(plan.MCPURL, mcpURL) && !o.Follow {
		if err := o.Ask(FollowQuestion(plan.MCPURL, "your account's server", mcpURL)); err != nil {
			return nil, nil, err
		}
	}
	// Syncing moves when the account isn't on the server this machine
	// uses now, whichever server was named.
	if t.HasRemote && !SameServer(mcpURL, t.Current.URL) && !o.SwitchServer && (o.Agreed == "" || !SameServer(mcpURL, o.Agreed)) {
		moved := *t
		moved.Server = mcpURL
		if err := o.Ask(moved.ServerSwitchQuestion()); err != nil {
			return nil, nil, err
		}
	}

	dest := plan
	if !SameServer(mcpURL, plan.MCPURL) {
		if dest, err = login.Discover(ctx, nil, mcpURL); err != nil {
			return nil, nil, fmt.Errorf("your account lives on %s, but signing in there failed: %w", login.HostOf(mcpURL), err)
		}
		// The sign-in was made with the named server's identity
		// provider; a server with another one is not its to hand to.
		if dest.Issuer != plan.Issuer {
			return nil, nil, fmt.Errorf("your account's server, %s, signs in with a different identity provider than %s; nothing changed", login.HostOf(mcpURL), login.HostOf(plan.MCPURL))
		}
		if dest.ClientID != plan.ClientID {
			return nil, nil, &OtherClientError{Server: dest.MCPURL}
		}
		d := *dest
		d.AccountService = plan.AccountService
		dest = &d
	}
	ng, err := login.Refresh(ctx, nil, plan.TokenURL, plan.ClientID, dest.MCPURL, g.RefreshToken)
	if err != nil {
		return nil, nil, fmt.Errorf("signing in to %s: %w", login.HostOf(dest.MCPURL), err)
	}
	if ng.RefreshToken == "" {
		ng.RefreshToken = g.RefreshToken
	}
	return dest, ng, nil
}

// SettingUpError means the account was still being set up when the
// wait for it ran out.
type SettingUpError struct{ Host string }

func (e *SettingUpError) Error() string {
	return fmt.Sprintf("your account at %s is still being set up.\nNothing changed on this machine; run shmem login again in a few minutes", e.Host)
}

// locate asks plan's account service where the account lives, waiting
// up to wait (zero: provisionWait) while it is being set up.
func locate(ctx context.Context, plan *login.Plan, g *login.Grant, wait time.Duration) (string, error) {
	host := login.HostOf(plan.AccountService)
	if wait <= 0 {
		wait = provisionWait
	}
	deadline := time.Now().Add(wait)
	for {
		p, err := login.Locate(ctx, nil, plan.AccountService, g.AccessToken)
		if err != nil {
			return "", err
		}
		if p.MCPURL != "" {
			return p.MCPURL, nil
		}
		why := p.Message
		if why == "" && p.Status != "" {
			why = "status: " + p.Status
		}
		if why != "" {
			why = " (" + why + ")"
		}
		if p.Status != login.StatusProvisioning {
			return "", fmt.Errorf("%s has no server for your account%s.\nNothing changed on this machine", host, why)
		}
		if time.Now().Add(provisionPoll).After(deadline) {
			return "", &SettingUpError{Host: host}
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(provisionPoll):
		}
	}
}
