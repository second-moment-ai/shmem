// Package orgs holds a server's organizations: who belongs to which,
// with what role, and who has been invited.
//
// Every server has one default organization. An account that no other
// organization lists is a member of it, so a server nobody set up
// organizations on has exactly one, holding everyone. Sharing never
// crosses an organization, which the callers of this package enforce
// (see internal/permissions and mcpserver).
//
// The records live in one file, <server root>/orgs.json, read and
// written only through Store. Nothing outside this package reads the
// file, so the records can move into a database keyed by organization
// without changing a caller.
package orgs

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/second-moment-ai/shmem/internal/flock"
)

// DefaultSlug is the default organization's slug unless the operator
// chose another when the server first started (SHMEM_ORG_SLUG).
const DefaultSlug = "default"

// AdminsGroup is the local name of the built-in group holding an
// organization's admins: "<slug>/admins". It is computed from the
// member list, never stored, and cannot be created as a real group.
const AdminsGroup = "admins"

// Role is a member's role in an organization.
type Role string

const (
	RoleAdmin  Role = "admin"
	RoleMember Role = "member"
)

// ParseRole reads a role as a person types it.
func ParseRole(s string) (Role, error) {
	switch Role(strings.ToLower(strings.TrimSpace(s))) {
	case RoleAdmin:
		return RoleAdmin, nil
	case RoleMember, "":
		return RoleMember, nil
	}
	return "", fmt.Errorf("unknown role %q (use admin or member)", s)
}

// Sentinel errors. Callers match them with errors.Is; the text of a
// wrapped error says what to do next.
var (
	ErrNotFound      = errors.New("organization not found")
	ErrExists        = errors.New("organization already exists")
	ErrInvalidSlug   = errors.New("invalid organization name")
	ErrNotAdmin      = errors.New("only an organization admin can do this")
	ErrNotMember     = errors.New("not a member of this organization")
	ErrLastAdmin     = errors.New("an organization must keep at least one admin")
	ErrNoInvite      = errors.New("no pending invitation")
	ErrAlreadyMember = errors.New("already a member")
	ErrDefaultOrg    = errors.New("everyone on this server belongs to its default organization")
	ErrSingleOrg     = errors.New("this server has a single organization")
)

// Invite is a pending invitation to an organization, addressed to an
// email or an account id.
type Invite struct {
	Email string    `json:"email"`
	Role  Role      `json:"role"`
	By    string    `json:"by"`
	At    time.Time `json:"at"`
}

// Settings are an organization's switches.
type Settings struct {
	// MemberCreateProjects lets members who are not admins create
	// organization projects. Nil means yes.
	MemberCreateProjects *bool `json:"projects_member_create,omitempty"`
}

// MembersCreateProjects reports the MemberCreateProjects setting.
func (s Settings) MembersCreateProjects() bool {
	return s.MemberCreateProjects == nil || *s.MemberCreateProjects
}

// Org is one organization's record.
type Org struct {
	Name string `json:"name"`
	// IDPOrg is the identity provider's id for this organization, when
	// it has one there: a token carrying it as org_id places its account
	// here.
	IDPOrg string `json:"idp_org_id,omitempty"`
	// Members maps account to role. The default organization lists only
	// the accounts whose role was set; everyone else on the server is a
	// member of it without an entry.
	Members   map[string]Role `json:"members,omitempty"`
	Invites   []Invite        `json:"invites,omitempty"`
	Settings  Settings        `json:"settings"`
	CreatedBy string          `json:"created_by,omitempty"`
	CreatedAt time.Time       `json:"created_at,omitzero"`
}

// Admins lists the organization's admins, sorted.
func (o *Org) Admins() []string {
	var out []string
	for a, r := range o.Members {
		if r == RoleAdmin {
			out = append(out, a)
		}
	}
	sort.Strings(out)
	return out
}

// File is the on-disk format of orgs.json.
type File struct {
	// Default is the default organization's slug.
	Default string          `json:"default"`
	Orgs    map[string]*Org `json:"orgs"`
	// Redirects maps a project that moved into an organization, as
	// "owner/name", to where it lives now, as "slug/name".
	Redirects map[string]string `json:"redirects,omitempty"`
}

// slugRe is the shape of a slug: what a group or project name allows,
// so a slug can stand before the slash in either.
var slugRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*[a-z0-9]$|^[a-z0-9]$`)

const maxSlugLength = 40

// ValidateSlug checks an organization slug.
func ValidateSlug(slug string) error {
	if len(slug) > maxSlugLength {
		return fmt.Errorf("%w: %q is longer than %d characters", ErrInvalidSlug, slug, maxSlugLength)
	}
	if !slugRe.MatchString(slug) {
		return fmt.Errorf("%w: %q must be lowercase letters, digits and hyphens", ErrInvalidSlug, slug)
	}
	return nil
}

// Store reads and writes a server's organizations.
type Store struct {
	root string

	mu     sync.Mutex
	cached *File
	stamp  fileStamp
}

type fileStamp struct {
	mod  time.Time
	size int64
	ok   bool
}

// Open returns the Store for the server rooted at serverRoot. It reads
// nothing until asked.
func Open(serverRoot string) *Store {
	return &Store{root: serverRoot}
}

func (s *Store) path() string { return filepath.Join(s.root, "orgs.json") }

// Root is the data root of an organization's own projects.
func (s *Store) Root(slug string) string {
	return filepath.Join(s.root, "orgs", slug)
}

// defaultSlug is the slug a server that has no orgs.json yet gives its
// default organization.
func defaultSlug() string {
	if v := strings.TrimSpace(os.Getenv("SHMEM_ORG_SLUG")); v != "" && ValidateSlug(v) == nil {
		return v
	}
	return DefaultSlug
}

func defaultName() string {
	if v := strings.TrimSpace(os.Getenv("SHMEM_ORG_NAME")); v != "" {
		return v
	}
	return "Default organization"
}

// normalize fills what a file may leave out, so every reader sees a
// default organization.
func normalize(f *File) {
	if f.Orgs == nil {
		f.Orgs = map[string]*Org{}
	}
	if f.Default == "" {
		f.Default = defaultSlug()
	}
	if f.Orgs[f.Default] == nil {
		f.Orgs[f.Default] = &Org{Name: defaultName()}
	}
	for _, o := range f.Orgs {
		if o.Members == nil {
			o.Members = map[string]Role{}
		}
	}
}

// read loads orgs.json, without the cache. A missing file is a server
// with only its default organization.
func (s *Store) read() (*File, fileStamp, error) {
	var f File
	var st fileStamp
	data, err := os.ReadFile(s.path())
	switch {
	case os.IsNotExist(err):
	case err != nil:
		return nil, st, fmt.Errorf("read orgs file: %w", err)
	default:
		if err := json.Unmarshal(data, &f); err != nil {
			return nil, st, fmt.Errorf("parse orgs file: %w", err)
		}
		if fi, err := os.Stat(s.path()); err == nil {
			st = fileStamp{mod: fi.ModTime(), size: fi.Size(), ok: true}
		}
	}
	normalize(&f)
	return &f, st, nil
}

// Load returns the server's organizations. The result is shared with
// the Store's cache and must not be changed; Update is the way to
// write.
func (s *Store) Load() (*File, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var now fileStamp
	if fi, err := os.Stat(s.path()); err == nil {
		now = fileStamp{mod: fi.ModTime(), size: fi.Size(), ok: true}
	}
	if s.cached != nil && now == s.stamp {
		return s.cached, nil
	}
	f, st, err := s.read()
	if err != nil {
		return nil, err
	}
	s.cached, s.stamp = f, st
	return f, nil
}

// Update applies fn to the organizations under the file lock and saves
// the result. An error from fn saves nothing.
func (s *Store) Update(fn func(*File) error) error {
	if err := os.MkdirAll(s.root, 0700); err != nil {
		return fmt.Errorf("create server root: %w", err)
	}
	release, err := flock.Lock(s.path() + ".lock")
	if err != nil {
		return fmt.Errorf("orgs lock: %w", err)
	}
	defer release()
	f, _, err := s.read()
	if err != nil {
		return err
	}
	if err := fn(f); err != nil {
		return err
	}
	data, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal orgs: %w", err)
	}
	tmp := s.path() + ".tmp"
	if err := os.WriteFile(tmp, append(data, '\n'), 0600); err != nil {
		return fmt.Errorf("write orgs tmp: %w", err)
	}
	if err := os.Rename(tmp, s.path()); err != nil {
		return fmt.Errorf("replace orgs file: %w", err)
	}
	s.mu.Lock()
	s.cached, s.stamp = nil, fileStamp{}
	s.mu.Unlock()
	return nil
}

// orgOf is OrgOf on a loaded file.
func orgOf(f *File, account string) (slug string, role Role) {
	for name, o := range f.Orgs {
		if name == f.Default {
			continue
		}
		if r, ok := o.Members[account]; ok {
			return name, r
		}
	}
	if r, ok := f.Orgs[f.Default].Members[account]; ok {
		return f.Default, r
	}
	return f.Default, RoleMember
}

// OrgOf returns the organization an account belongs to and its role
// there. Every account belongs to exactly one: the default, unless
// another lists it.
func (s *Store) OrgOf(account string) (slug string, role Role, err error) {
	f, err := s.Load()
	if err != nil {
		return "", "", err
	}
	slug, role = orgOf(f, account)
	return slug, role, nil
}

// IsAdmin reports whether account is an admin of the organization slug.
func (s *Store) IsAdmin(slug, account string) bool {
	in, role, err := s.OrgOf(account)
	return err == nil && in == slug && role == RoleAdmin
}

// IsOrg reports whether name is an organization's slug.
func (s *Store) IsOrg(name string) bool {
	f, err := s.Load()
	if err != nil {
		return false
	}
	_, ok := f.Orgs[name]
	return ok
}

// Get returns an organization's record, a copy the caller may keep.
func (s *Store) Get(slug string) (Org, error) {
	f, err := s.Load()
	if err != nil {
		return Org{}, err
	}
	o, ok := f.Orgs[slug]
	if !ok {
		return Org{}, fmt.Errorf("%w: %q", ErrNotFound, slug)
	}
	return copyOrg(o), nil
}

func copyOrg(o *Org) Org {
	c := *o
	c.Members = make(map[string]Role, len(o.Members))
	for k, v := range o.Members {
		c.Members[k] = v
	}
	c.Invites = append([]Invite(nil), o.Invites...)
	return c
}

// Default returns the default organization's slug.
func (s *Store) Default() (string, error) {
	f, err := s.Load()
	if err != nil {
		return "", err
	}
	return f.Default, nil
}

// Slugs lists every organization, the default first.
func (s *Store) Slugs() ([]string, error) {
	f, err := s.Load()
	if err != nil {
		return nil, err
	}
	var rest []string
	for name := range f.Orgs {
		if name != f.Default {
			rest = append(rest, name)
		}
	}
	sort.Strings(rest)
	return append([]string{f.Default}, rest...), nil
}

// Members lists an organization's members with their roles. The default
// organization's are computed: every account in accounts that no other
// organization lists.
func (s *Store) Members(slug string, accounts []string) (map[string]Role, error) {
	f, err := s.Load()
	if err != nil {
		return nil, err
	}
	o, ok := f.Orgs[slug]
	if !ok {
		return nil, fmt.Errorf("%w: %q", ErrNotFound, slug)
	}
	out := map[string]Role{}
	if slug != f.Default {
		for a, r := range o.Members {
			out[a] = r
		}
		return out, nil
	}
	for _, a := range accounts {
		if in, role := orgOf(f, a); in == slug {
			out[a] = role
		}
	}
	for a, r := range o.Members {
		if in, _ := orgOf(f, a); in == slug {
			out[a] = r
		}
	}
	return out, nil
}

// sameID compares an invitation's address with an account id or one of
// its emails, ignoring case and surrounding space.
func sameID(a, b string) bool {
	return strings.EqualFold(strings.TrimSpace(a), strings.TrimSpace(b))
}

func invitedAt(o *Org, ids []string) int {
	for i, inv := range o.Invites {
		for _, id := range ids {
			if id != "" && sameID(inv.Email, id) {
				return i
			}
		}
	}
	return -1
}

// PendingInvite is an invitation as its invitee sees it.
type PendingInvite struct {
	Org  string
	Name string
	Invite
}

// AnyInvites reports whether any organization has an invitation
// pending, so a caller can skip working out an account's addresses when
// none could match.
func (s *Store) AnyInvites() bool {
	f, err := s.Load()
	if err != nil {
		return false
	}
	for _, o := range f.Orgs {
		if len(o.Invites) > 0 {
			return true
		}
	}
	return false
}

// InvitesFor lists the invitations addressed to an account: ids are
// the account's id and any email it signs in with.
func (s *Store) InvitesFor(ids ...string) ([]PendingInvite, error) {
	f, err := s.Load()
	if err != nil {
		return nil, err
	}
	var out []PendingInvite
	for slug, o := range f.Orgs {
		if i := invitedAt(o, ids); i >= 0 {
			out = append(out, PendingInvite{Org: slug, Name: o.Name, Invite: o.Invites[i]})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Org < out[j].Org })
	return out, nil
}

// Create makes a new organization with creator as its first admin,
// moving creator out of the organization they were in. taken reports
// whether a name is already an account id: a slug stands where an
// account id does in a project name, so the two must not collide.
func (s *Store) Create(slug, name, creator string, taken func(string) bool) error {
	if err := ValidateSlug(slug); err != nil {
		return err
	}
	if slug == AdminsGroup {
		return fmt.Errorf("%w: %q is reserved", ErrInvalidSlug, slug)
	}
	if taken != nil && taken(slug) {
		return fmt.Errorf("%w: %q is already an account on this server", ErrExists, slug)
	}
	if strings.TrimSpace(name) == "" {
		name = slug
	}
	return s.Update(func(f *File) error {
		if _, ok := f.Orgs[slug]; ok {
			return fmt.Errorf("%w: %q", ErrExists, slug)
		}
		if creator != "" {
			if err := leaveLocked(f, creator); err != nil {
				return err
			}
		}
		o := &Org{Name: strings.TrimSpace(name), Members: map[string]Role{}, CreatedBy: creator, CreatedAt: time.Now().UTC()}
		if creator != "" {
			o.Members[creator] = RoleAdmin
		}
		f.Orgs[slug] = o
		return nil
	})
}

// leaveLocked takes account out of the organization it is in, leaving
// it in the default. An organization's last admin cannot leave it: the
// default organization is exempt, since the server operator names its
// admins.
func leaveLocked(f *File, account string) error {
	slug, role := orgOf(f, account)
	o := f.Orgs[slug]
	if slug != f.Default && role == RoleAdmin && len(o.Admins()) == 1 {
		return fmt.Errorf("%w: make someone else an admin of %q first", ErrLastAdmin, slug)
	}
	delete(o.Members, account)
	return nil
}

// CanLeave reports why account cannot leave its organization, as
// leaving, being placed elsewhere or accepting an invitation would
// require: nil when it can.
func (s *Store) CanLeave(account string) error {
	f, err := s.Load()
	if err != nil {
		return err
	}
	slug, role := orgOf(f, account)
	if slug != f.Default && role == RoleAdmin && len(f.Orgs[slug].Admins()) == 1 {
		return fmt.Errorf("%w: make someone else an admin of %q first", ErrLastAdmin, slug)
	}
	return nil
}

// requireAdmin checks that by is an admin of slug. An empty by is the
// server operator, who needs no role.
func requireAdmin(f *File, slug, by string) (*Org, error) {
	o, ok := f.Orgs[slug]
	if !ok {
		return nil, fmt.Errorf("%w: %q", ErrNotFound, slug)
	}
	if by == "" {
		return o, nil
	}
	if in, role := orgOf(f, by); in != slug || role != RoleAdmin {
		return nil, fmt.Errorf("%w (%s)", ErrNotAdmin, slug)
	}
	return o, nil
}

// Invite records an invitation to slug for email, sent by the admin
// by. memberIDs returns the emails an account signs in with, so an
// address that already names a member is refused.
func (s *Store) Invite(slug, by, email string, role Role, memberIDs func(account string) []string) error {
	email = strings.TrimSpace(email)
	if email == "" {
		return errors.New("an invitation needs an email or account")
	}
	return s.Update(func(f *File) error {
		o, err := requireAdmin(f, slug, by)
		if err != nil {
			return err
		}
		if slug == f.Default {
			return fmt.Errorf("%w: nobody needs an invitation to it", ErrDefaultOrg)
		}
		for a := range o.Members {
			ids := []string{a}
			if memberIDs != nil {
				ids = append(ids, memberIDs(a)...)
			}
			for _, id := range ids {
				if sameID(id, email) {
					return fmt.Errorf("%w: %s is in %s", ErrAlreadyMember, email, slug)
				}
			}
		}
		if i := invitedAt(o, []string{email}); i >= 0 {
			o.Invites[i].Role, o.Invites[i].By, o.Invites[i].At = role, by, time.Now().UTC()
			return nil
		}
		o.Invites = append(o.Invites, Invite{Email: email, Role: role, By: by, At: time.Now().UTC()})
		return nil
	})
}

// CancelInvite withdraws an invitation, by an admin.
func (s *Store) CancelInvite(slug, by, email string) error {
	return s.Update(func(f *File) error {
		o, err := requireAdmin(f, slug, by)
		if err != nil {
			return err
		}
		i := invitedAt(o, []string{email})
		if i < 0 {
			return fmt.Errorf("%w for %s in %s", ErrNoInvite, email, slug)
		}
		o.Invites = append(o.Invites[:i], o.Invites[i+1:]...)
		return nil
	})
}

// Accept moves account into slug on the strength of an invitation
// addressed to one of ids.
func (s *Store) Accept(slug, account string, ids []string) error {
	return s.Update(func(f *File) error {
		o, ok := f.Orgs[slug]
		if !ok {
			return fmt.Errorf("%w: %q", ErrNotFound, slug)
		}
		i := invitedAt(o, append([]string{account}, ids...))
		if i < 0 {
			return fmt.Errorf("%w to %s", ErrNoInvite, slug)
		}
		if in, _ := orgOf(f, account); in == slug {
			o.Invites = append(o.Invites[:i], o.Invites[i+1:]...)
			return nil
		}
		if err := leaveLocked(f, account); err != nil {
			return err
		}
		role := o.Invites[i].Role
		if role == "" {
			role = RoleMember
		}
		o.Members[account] = role
		o.Invites = append(o.Invites[:i], o.Invites[i+1:]...)
		return nil
	})
}

// Decline drops an invitation addressed to one of ids.
func (s *Store) Decline(slug, account string, ids []string) error {
	return s.Update(func(f *File) error {
		o, ok := f.Orgs[slug]
		if !ok {
			return fmt.Errorf("%w: %q", ErrNotFound, slug)
		}
		i := invitedAt(o, append([]string{account}, ids...))
		if i < 0 {
			return fmt.Errorf("%w to %s", ErrNoInvite, slug)
		}
		o.Invites = append(o.Invites[:i], o.Invites[i+1:]...)
		return nil
	})
}

// Place puts account in slug as a member, with no invitation: an
// identity provider said it belongs there. It reports whether the
// account moved.
func (s *Store) Place(slug, account string) (moved bool, err error) {
	if in, _, lerr := s.OrgOf(account); lerr == nil && in == slug {
		return false, nil
	}
	err = s.Update(func(f *File) error {
		o, ok := f.Orgs[slug]
		if !ok {
			return fmt.Errorf("%w: %q", ErrNotFound, slug)
		}
		if in, _ := orgOf(f, account); in == slug {
			return nil
		}
		if err := leaveLocked(f, account); err != nil {
			return err
		}
		if slug != f.Default {
			o.Members[account] = RoleMember
		}
		moved = true
		return nil
	})
	return moved, err
}

// SetRole changes a member's role, by an admin. Demoting the last
// admin is refused.
func (s *Store) SetRole(slug, by, account string, role Role) error {
	return s.Update(func(f *File) error {
		o, err := requireAdmin(f, slug, by)
		if err != nil {
			return err
		}
		in, cur := orgOf(f, account)
		if in != slug {
			return fmt.Errorf("%w: %s is not in %s", ErrNotMember, account, slug)
		}
		if cur == RoleAdmin && role != RoleAdmin && len(o.Admins()) == 1 {
			return fmt.Errorf("%w: make someone else an admin of %q first", ErrLastAdmin, slug)
		}
		if slug == f.Default && role == RoleMember {
			delete(o.Members, account) // unlisted is a member
			return nil
		}
		o.Members[account] = role
		return nil
	})
}

// Remove takes a member out of slug, by an admin, leaving them in the
// default organization. Nobody is removed from the default itself.
func (s *Store) Remove(slug, by, account string) error {
	return s.Update(func(f *File) error {
		o, err := requireAdmin(f, slug, by)
		if err != nil {
			return err
		}
		if slug == f.Default {
			return fmt.Errorf("%w: remove the account from the server instead", ErrDefaultOrg)
		}
		if _, ok := o.Members[account]; !ok {
			return fmt.Errorf("%w: %s is not in %s", ErrNotMember, account, slug)
		}
		if o.Members[account] == RoleAdmin && len(o.Admins()) == 1 {
			return fmt.Errorf("%w: make someone else an admin of %q first", ErrLastAdmin, slug)
		}
		delete(o.Members, account)
		return nil
	})
}

// Leave takes account out of its organization, back to the default.
func (s *Store) Leave(account string) (left string, err error) {
	err = s.Update(func(f *File) error {
		slug, _ := orgOf(f, account)
		if slug == f.Default {
			return ErrDefaultOrg
		}
		left = slug
		return leaveLocked(f, account)
	})
	return left, err
}

// SetSettings replaces an organization's settings, by an admin.
func (s *Store) SetSettings(slug, by string, change func(*Settings) error) error {
	return s.Update(func(f *File) error {
		o, err := requireAdmin(f, slug, by)
		if err != nil {
			return err
		}
		return change(&o.Settings)
	})
}

// SetIDPOrg records the identity provider's id for slug. An id maps to
// one organization.
func (s *Store) SetIDPOrg(slug, id string) error {
	id = strings.TrimSpace(id)
	return s.Update(func(f *File) error {
		o, ok := f.Orgs[slug]
		if !ok {
			return fmt.Errorf("%w: %q", ErrNotFound, slug)
		}
		if id != "" {
			for other, oo := range f.Orgs {
				if other != slug && oo.IDPOrg == id {
					return fmt.Errorf("%w: %s already maps to %s", ErrExists, id, other)
				}
			}
		}
		o.IDPOrg = id
		return nil
	})
}

// ByIDPOrg returns the organization an identity provider's id maps to.
func (s *Store) ByIDPOrg(id string) (slug string, ok bool) {
	if id == "" {
		return "", false
	}
	f, err := s.Load()
	if err != nil {
		return "", false
	}
	for name, o := range f.Orgs {
		if o.IDPOrg == id {
			return name, true
		}
	}
	return "", false
}

// SetName renames an organization's display name, by the operator.
func (s *Store) SetName(slug, name string) error {
	return s.Update(func(f *File) error {
		o, ok := f.Orgs[slug]
		if !ok {
			return fmt.Errorf("%w: %q", ErrNotFound, slug)
		}
		o.Name = strings.TrimSpace(name)
		return nil
	})
}

// AddRedirect records that the project from ("owner/name") now lives at
// to ("slug/name").
func (s *Store) AddRedirect(from, to string) error {
	return s.Update(func(f *File) error {
		if f.Redirects == nil {
			f.Redirects = map[string]string{}
		}
		f.Redirects[from] = to
		return nil
	})
}

// Redirect returns where a moved project lives now.
func (s *Store) Redirect(from string) (to string, ok bool) {
	f, err := s.Load()
	if err != nil {
		return "", false
	}
	to, ok = f.Redirects[from]
	return to, ok
}
