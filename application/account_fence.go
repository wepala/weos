// Copyright (C) 2026 Wepala, LLC
//
// This program is free software: you can redistribute it and/or modify
// it under the terms of the GNU Affero General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// This program is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
// GNU Affero General Public License for more details.
//
// You should have received a copy of the GNU Affero General Public License
// along with this program.  If not, see <https://www.gnu.org/licenses/>.

package application

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/wepala/weos/v3/domain/entities"
	"github.com/wepala/weos/v3/domain/repositories"
	"github.com/wepala/weos/v3/internal/config"

	"github.com/akeemphilbert/pericarp/pkg/auth"
	authentities "github.com/akeemphilbert/pericarp/pkg/auth/domain/entities"
	authrepos "github.com/akeemphilbert/pericarp/pkg/auth/domain/repositories"
	"go.uber.org/fx"
)

// The account fence (ACCOUNT_MODE). One instance can hold many accounts only
// when every record names the account that owns it. This file is the write
// half: what happens to a write that names no account. The read half — the
// account predicate on every scoped read — reads Armed before it applies.
//
//	off      a write with no account is stored with none, as before the setting
//	single   it is stored under the instance's one account and logged as an
//	         error naming the rail; refused once the instance holds a second
//	         account; stored with none while the instance holds no account yet
//	shared   it is refused with entities.ErrNoAccount, and the rail is logged
//
// Two kinds of write belong to the instance and to no person, in every mode:
// a resource whose type a preset declares instance-scoped, and a write made
// under WithInstanceWrite (preset fixtures). Outside "off" they are stored
// under InstanceAccountID, so they are never counted as ownerless and never
// adopted into a person's account.

// InstanceAccountID is the owner of a record that belongs to the instance and
// to no person: instance configuration, and the reference data a preset seeds.
// It is entities.InstanceAccountID, named here for the callers of the fence.
const InstanceAccountID = entities.InstanceAccountID

// The values of PresetResourceType.AccountScope. The empty value is the
// default, a type whose records belong to an account and are read inside it as
// the instance's ACCOUNT_VISIBILITY says.
const (
	// AccountScopeInstance declares a type instance-scoped: its records are
	// the instance's own.
	AccountScopeInstance = "instance"
	// AccountScopeMember declares a type member-private: inside the account
	// fence a record is read by its creator, or a member holding a read grant.
	// A role in the account does not open it (AccountFence.closedToRoles).
	AccountScopeMember = "member"
	// AccountScopeAccount declares a type account-shared: every member and
	// agent of the account reads its records.
	AccountScopeAccount = "account"
)

type instanceWriteKey struct{}

// WithInstanceWrite marks ctx as writing for the instance itself rather than
// for a person. Outside ACCOUNT_MODE=off a resource created under it is owned
// by InstanceAccountID and names no creator, whoever is signed in.
func WithInstanceWrite(ctx context.Context) context.Context {
	return context.WithValue(ctx, instanceWriteKey{}, true)
}

func isInstanceWrite(ctx context.Context) bool {
	v, _ := ctx.Value(instanceWriteKey{}).(bool)
	return v
}

// withoutInstanceWrite returns ctx with no WithInstanceWrite mark. A record
// written for a person while the instance writes — a notification a fixture
// raises for its recipient — is that person's, not the instance's.
func withoutInstanceWrite(ctx context.Context) context.Context {
	if !isInstanceWrite(ctx) {
		return ctx
	}
	return context.WithValue(ctx, instanceWriteKey{}, false)
}

type writeRailKey struct{}

// WithWriteRail names the rail a write comes from — a boot pass, a ticker, a
// tool — so that the log of a write with no account names it. A rail that
// forgot its account usually forgot this too; the log then names the calling
// function instead.
func WithWriteRail(ctx context.Context, rail string) context.Context {
	return context.WithValue(ctx, writeRailKey{}, rail)
}

type writeAccountKey struct{}

// writeAccountFrom is the account SystemForAccount named for a caller with no
// identity.
func writeAccountFrom(ctx context.Context) string {
	v, _ := ctx.Value(writeAccountKey{}).(string)
	return v
}

// withoutWriteAccount returns ctx with no account named by SystemForAccount.
// A record written for somebody else — a notification for its recipient —
// is not the work's account's merely because the work named it: the caller
// resolves the account it belongs to, and when none resolves, the fence must
// judge the write as one that names no account.
func withoutWriteAccount(ctx context.Context) context.Context {
	if writeAccountFrom(ctx) == "" {
		return ctx
	}
	return context.WithValue(ctx, writeAccountKey{}, "")
}

// SystemForAccount returns ctx for system work done for one account — a boot
// pass, a ticker, the stdio server — which no signed-in person asked for and
// which, outside ACCOUNT_MODE=off, has no account to write under otherwise.
// Every record written under it belongs to accountID.
//
// actor is the agent the work acts as, usually the creator of the record it
// maintains: the context then carries that agent's identity in the account,
// and reads are scoped as that agent's. With no actor the context carries no
// identity, so reads stay the system's, and only the account of what it
// writes is named.
func SystemForAccount(ctx context.Context, accountID, actor string) context.Context {
	if actor == "" {
		return context.WithValue(ctx, writeAccountKey{}, accountID)
	}
	id := &auth.Identity{AgentID: actor}
	if accountID != "" {
		id.AccountIDs = []string{accountID}
		id.ActiveAccountID = accountID
	}
	return auth.ContextWithAgent(ctx, id)
}

// AccountForAgent resolves the account a record written FOR an agent — a
// notification for its recipient — belongs to. It is always an account the
// agent is a member of: the account of the work in hand (the caller's active
// account, or the one SystemForAccount named) when the agent is a member of
// it, else the one account the agent is a member of, else the one personal
// account among the several the agent is a member of. It returns "" when none
// of these holds, and the write is then judged by the instance's ACCOUNT_MODE.
//
// The sender's account alone is never enough. A record stored under an
// account its recipient is not in would be erased with the sender's account,
// and hidden from the recipient once reads are fenced by account.
//
// With no account repository it cannot check a membership, and it returns the
// account of the work in hand as it stands.
func AccountForAgent(ctx context.Context, accounts authrepos.AccountRepository, agentID string) string {
	work := writeAccountFrom(ctx)
	if ident := auth.AgentFromCtx(ctx); ident != nil && ident.ActiveAccountID != "" {
		work = ident.ActiveAccountID
	}
	if accounts == nil {
		return work
	}
	if agentID == "" {
		return ""
	}
	if work != "" {
		if role, err := accounts.FindMemberRole(ctx, work, agentID); err == nil && role != "" {
			return work
		}
	}
	memberOf, err := accounts.FindByMember(ctx, agentID)
	if err != nil {
		return ""
	}
	// The agent's one account; or, for an agent in several, the one personal
	// account among them. Two candidates of the same standing are not chosen
	// between: the answer is none, and the fence then judges the write.
	var all, personal []string
	for _, a := range memberOf {
		if a == nil {
			continue
		}
		all = append(all, a.GetID())
		if a.AccountType() == authentities.AccountTypePersonal {
			personal = append(personal, a.GetID())
		}
	}
	switch {
	case len(all) == 1:
		return all[0]
	case len(personal) == 1:
		return personal[0]
	default:
		return ""
	}
}

// ScopeFromContext is the read scope of the caller on ctx, the one boundary
// every read of a signed-in person or of a named account draws:
//
//   - a caller with an identity reads as that agent, in its active account;
//   - work SystemForAccount named an account for, with no actor, reads every
//     row of that account (AccountWide);
//   - any other caller is the system, and gets nil.
//
// The repository applies it: unarmed, as the per-member rule it always was
// (an AccountWide scope reads as nil does); armed, inside the account fence.
// A rail that reads for a caller passes this, never a scope of its own.
func ScopeFromContext(ctx context.Context) *repositories.VisibilityScope {
	if identity := auth.AgentFromCtx(ctx); identity != nil {
		return &repositories.VisibilityScope{AgentID: identity.AgentID, AccountID: identity.ActiveAccountID}
	}
	if account := writeAccountFrom(ctx); account != "" {
		return &repositories.VisibilityScope{AccountID: account, AccountWide: true}
	}
	return nil
}

// AccountWideScope is the read scope of work done for the account the caller
// on ctx works in — the signed-in person's active account, or the one
// SystemForAccount named: every row of that account, whoever created it. It is
// the scope of a rail that maintains an account's derived records (a ledger's
// write side), which must see every row of the account it maintains or write
// a second copy of the one it missed. It is nil for the system.
func AccountWideScope(ctx context.Context) *repositories.VisibilityScope {
	scope := ScopeFromContext(ctx)
	if scope == nil || scope.AccountID == "" {
		return nil
	}
	return &repositories.VisibilityScope{AccountID: scope.AccountID, AccountWide: true}
}

// AccountFence decides the account of a write that named none, and holds
// whether the instance's history is fully owned.
type AccountFence struct {
	mode           string
	reader         repositories.AccountFenceReader
	logger         entities.Logger
	instanceScoped map[string]bool
	// visibility is the instance's ACCOUNT_VISIBILITY, and scopes the
	// AccountScope each type declares: together they say who inside an
	// account reads a type's records once the fence is armed.
	visibility string
	scopes     map[string]string
	// instanceAdmin is INSTANCE_ADMIN_ACCOUNT: the account whose owners and
	// admins change the instance's own records. Empty, the instance names
	// none.
	instanceAdmin string
	// armed is set once a check found no record without an account. The read
	// fence applies only then: until an instance's old history is adopted, a
	// predicate on the account would hide a person's own records from them.
	armed atomic.Bool
	// named holds the rails already named at ERROR in this process, so a rail
	// that forgets its account on every tick is named once and not per write.
	named sync.Map
}

// ErrAccountModeOff refuses an account named for a session on an instance
// whose ACCOUNT_MODE is off: the fence gives no write an account there, so the
// name would be checked and then ignored.
var ErrAccountModeOff = errors.New("ACCOUNT_MODE is off, so no record is given an account; " +
	"set ACCOUNT_MODE=single or ACCOUNT_MODE=shared to write for an account")

// AccountFenceParams bundles the fence's dependencies.
type AccountFenceParams struct {
	fx.In
	Config   config.Config
	Reader   repositories.AccountFenceReader `optional:"true"`
	Logger   entities.Logger
	Registry *PresetRegistry `optional:"true"`
	// Lifecycle is the application's; nil in a test that builds the fence by
	// hand.
	Lifecycle fx.Lifecycle `optional:"true"`
}

// ProvideAccountFence wires the fence from the container.
//
// Outside ACCOUNT_MODE=off the start counts the records that name no account,
// so Armed says whether every record is owned in a server that runs nothing
// but core. The start does NOT adopt: it writes nothing. A binary that embeds
// core runs AdoptSoleAccount at its own start when it wants old history
// adopted there (mini-me does), and an operator runs
// `weos maintenance assign-owner --sole-account` otherwise. A count that fails
// is logged and leaves the fence unarmed; it never stops the start.
//
// An ACCOUNT_MODE that is not one of off, single and shared DOES stop the
// start (config.ErrInvalidAccountMode), and so does an ACCOUNT_VISIBILITY or an
// ACCOUNT_IMPERSONATION that is not one of its own values. Nothing on the start path calls
// Config.Validate, and a mistyped "shared" read as anything else would let
// writes through that the operator asked to refuse.
func ProvideAccountFence(p AccountFenceParams) (*AccountFence, error) {
	if err := p.Config.ValidateAccountMode(); err != nil {
		return nil, err
	}
	scoped := map[string]bool{}
	if p.Registry != nil {
		scoped = p.Registry.InstanceScopedTypes()
	}
	fence := NewAccountFence(p.Config.EffectiveAccountMode(), p.Reader, p.Logger, scoped)
	var declared map[string]string
	if p.Registry != nil {
		declared = p.Registry.AccountScopes()
	}
	fence.SetReadVisibility(p.Config.EffectiveAccountVisibility(), declared)
	// With no sign-in every caller is the seeded dev user and
	// INSTANCE_ADMIN_ACCOUNT is ignored — the schema-change guard says so at
	// start — so the fence ignores it too (Copilot review 6318165484).
	if p.Config.AuthEnabled() {
		fence.instanceAdmin = strings.TrimSpace(p.Config.InstanceAdminAccountID)
	}
	if fence.mode != config.AccountModeOff {
		// Who inside one account reads whose records, once the fence arms.
		// The default (member) is the narrower reading, so the start says
		// which is in effect and whether it was chosen (finding wm-d52vj7).
		source := "ACCOUNT_VISIBILITY"
		if p.Config.AccountVisibility == "" {
			source = "default"
		}
		p.Logger.Info(context.Background(), "account fence: read visibility inside an account",
			"mode", fence.mode, "accountVisibility", fence.visibility, "source", source,
			"typesWithOwnVisibility", len(declared))
	}
	if p.Lifecycle != nil && fence.mode != config.AccountModeOff && p.Reader != nil {
		p.Lifecycle.Append(fx.Hook{OnStart: func(ctx context.Context) error {
			left, err := fence.Refresh(ctx)
			switch {
			case err != nil:
				p.Logger.Warn(ctx, "account fence at start: could not count the records with no account; "+
					"the fence stays unarmed", "error", err)
			case left > 0:
				p.Logger.Warn(ctx, "account fence at start: records name no account, so the fence is not armed; "+
					"adopt them with `maintenance assign-owner --sole-account`, unless this binary adopts at its own start",
					"recordsWithNoAccount", left, "mode", fence.mode)
			}
			return nil
		}})
	}
	return fence, nil
}

// NewAccountFence builds a fence. instanceScoped holds the slugs of the types
// declared instance-scoped.
func NewAccountFence(
	mode string, reader repositories.AccountFenceReader, logger entities.Logger, instanceScoped map[string]bool,
) *AccountFence {
	if mode == "" {
		mode = config.AccountModeOff
	}
	return &AccountFence{mode: mode, reader: reader, logger: logger, instanceScoped: instanceScoped}
}

// SetReadVisibility sets who inside an account reads a type's records once the
// fence is armed: visibility is the instance's ACCOUNT_VISIBILITY, declared
// the AccountScope each type declares. The container sets it at start; a test
// that builds a fence by hand sets it here.
func (f *AccountFence) SetReadVisibility(visibility string, declared map[string]string) {
	f.visibility = visibility
	f.scopes = declared
}

// ScopeFromContext is ScopeFromContext, as the repository's read fence asks
// it (repositories.ReadFence).
func (f *AccountFence) ScopeFromContext(ctx context.Context) *repositories.VisibilityScope {
	return ScopeFromContext(ctx)
}

// SharedInAccount reports whether every member and agent of an account reads
// a type's records in it (repositories.ReadFence). A notification is its
// recipient's whatever its preset declares; a member-private type is read by
// its creator or a grant holder; an account-shared or instance-scoped type by
// everyone in the account; any other type as ACCOUNT_VISIBILITY says.
func (f *AccountFence) SharedInAccount(typeSlug string) bool {
	if f == nil || typeSlug == NotificationTypeSlug {
		return false
	}
	switch f.scopes[typeSlug] {
	case AccountScopeMember:
		return false
	case AccountScopeAccount, AccountScopeInstance:
		return true
	}
	if f.instanceScoped[typeSlug] {
		return true
	}
	return f.visibility == config.AccountVisibilityAccount
}

// closedToRoles reports whether a role in the account opens nothing of record:
// the fence is armed, the record's type is declared member-private, and the
// record names a creator. An owner or admin of the account is then answered as
// any other member is: they read the record on a grant alone
// (checkMemberAccess), and do not list, grant or revoke the permissions on it
// (canManagePermissions). Both ask here, because either one alone leaves a way
// to the record: a role that may still grant grants itself the read.
//
// From then on only the creator makes a grant, with one exception: an account
// adoption (weos maintenance adopt-account --write), which only the operator
// of the instance can run, gives the owner or admin it names a read grant on
// every record it moves, a member-private one included
// (grantReadForAdoption). And a grant that exists already keeps opening the
// record whoever made it — one an owner gave themselves before the fence
// armed, say, or before this rule — until the creator revokes it.
//
// Who changes or deletes a record by role does not depend on this. A record
// with no creator is nobody's in particular, so the account's owner keeps it.
func (f *AccountFence) closedToRoles(record *entities.Resource) bool {
	return f.Armed() && f.scopes[record.TypeSlug()] == AccountScopeMember && record.CreatedBy() != ""
}

// AccountSharing states SharedInAccount for every type at once
// (repositories.AccountSharingRule): the answer for a type nothing declares,
// which is ACCOUNT_VISIBILITY's, and the types whose answer differs from it.
// Only a declared, instance-scoped or notification type can differ, so those
// are the candidates, each judged by SharedInAccount itself.
func (f *AccountFence) AccountSharing() (bool, []string) {
	if f == nil {
		return false, nil
	}
	byDefault := f.visibility == config.AccountVisibilityAccount
	candidates := map[string]bool{NotificationTypeSlug: true}
	for slug := range f.scopes {
		candidates[slug] = true
	}
	for slug := range f.instanceScoped {
		candidates[slug] = true
	}
	var exceptions []string
	for slug := range candidates {
		if f.SharedInAccount(slug) != byDefault {
			exceptions = append(exceptions, slug)
		}
	}
	sort.Strings(exceptions)
	return byDefault, exceptions
}

var _ repositories.AccountSharingRule = (*AccountFence)(nil)

// InstanceAdminAccount is INSTANCE_ADMIN_ACCOUNT, the account whose owners and
// admins change the instance's own records; "" when the instance names none.
func (f *AccountFence) InstanceAdminAccount() string {
	if f == nil {
		return ""
	}
	return f.instanceAdmin
}

var _ repositories.ReadFence = (*AccountFence)(nil)

// wireLexicalReadFence gives the lexical index the fence its searches apply,
// so a keyword search reads only what a listing would (finding wm-pdhhrf). An
// index that cannot take one (the inactive fallback) is left unfenced.
func wireLexicalReadFence(index repositories.LexicalIndex, fence *AccountFence) {
	if i, ok := index.(interface{ SetReadFence(repositories.ReadFence) }); ok {
		i.SetReadFence(fence)
	}
}

// wireEventLogFence gives the event log the resource repository whose account
// fence its reads apply (story wm-lj4hjr.4, decision 3): armed, episodic
// recall answers only the events of the caller's own account's records.
// Unarmed — ACCOUNT_MODE=off included — the log reads as it always did.
//
// A log that cannot take the repository, or a repository it cannot read the
// fence through (a decorator around core's), leaves recall reading every
// account's events. Outside ACCOUNT_MODE=off that is logged at ERROR, and in
// ACCOUNT_MODE=shared it is refused, so the start fails rather than recall
// crossing accounts with no signal (finding wm-8p9qjt). Single keeps starting:
// it holds one account, so there is no other account to cross into yet.
func wireEventLogFence(
	events repositories.EventLogRepository, repo repositories.ResourceRepository, fence *AccountFence,
	logger entities.Logger,
) error {
	if e, ok := events.(interface {
		SetResourceRepository(repositories.ResourceRepository)
	}); ok {
		e.SetResourceRepository(repo)
	}
	if f, ok := events.(interface{ Fenced() bool }); ok && f.Fenced() {
		return nil
	}
	mode := fence.Mode()
	if mode == config.AccountModeOff {
		return nil
	}
	const msg = "account fence: the event log cannot apply the account fence, so episodic recall reads every account's events"
	if logger != nil {
		logger.Error(context.Background(), msg, "mode", mode,
			"eventLog", fmt.Sprintf("%T", events), "resourceRepository", fmt.Sprintf("%T", repo))
	}
	if mode == config.AccountModeShared {
		return fmt.Errorf("%s (eventLog %T, resourceRepository %T); ACCOUNT_MODE=shared refuses to start",
			msg, events, repo)
	}
	return nil
}

// wireReadFence gives the resource repository the fence its reads apply. A
// repository that cannot take one (a test double) is left unfenced.
func wireReadFence(repo repositories.ResourceRepository, fence *AccountFence) {
	if r, ok := repo.(interface{ SetReadFence(repositories.ReadFence) }); ok {
		r.SetReadFence(fence)
	}
}

// Mode is the instance's ACCOUNT_MODE.
func (f *AccountFence) Mode() string {
	if f == nil {
		return config.AccountModeOff
	}
	return f.mode
}

// Armed reports whether the instance's history is fully owned, so a read may
// be fenced by account. It is false in "off", and false until a count has
// found no record without an account: the one the application's start makes
// (ProvideAccountFence), the one a sole-account adoption ends with, or Refresh.
func (f *AccountFence) Armed() bool {
	return f != nil && f.mode != config.AccountModeOff && f.armed.Load()
}

// ownerlessProber is a fence reader that can say whether any record has no
// account without counting them: one existence probe per table.
type ownerlessProber interface {
	HasOwnerless(ctx context.Context) (bool, error)
}

// Refresh counts the records with no account and arms the fence when there
// are none. It returns the count. A reader that can probe is asked first, so
// a clean instance — every boot of one — is armed without a count.
func (f *AccountFence) Refresh(ctx context.Context) (int, error) {
	if f == nil || f.reader == nil {
		return 0, nil
	}
	if p, ok := f.reader.(ownerlessProber); ok {
		holds, err := p.HasOwnerless(ctx)
		if err != nil {
			return 0, fmt.Errorf("account fence: probe for the records with no account: %w", err)
		}
		if !holds {
			f.armed.Store(f.mode != config.AccountModeOff)
			return 0, nil
		}
	}
	n, err := f.reader.CountOwnerless(ctx)
	if err != nil {
		return 0, fmt.Errorf("account fence: count the records with no account: %w", err)
	}
	f.armed.Store(f.mode != config.AccountModeOff && n == 0)
	return n, nil
}

// InstanceScoped reports whether a type's records are the instance's own.
func (f *AccountFence) InstanceScoped(typeSlug string) bool {
	return f != nil && f.instanceScoped[typeSlug]
}

// WriteAccount returns the account a new record of typeSlug is stored under,
// given the account its writer named (callerAccount, which may be empty).
func (f *AccountFence) WriteAccount(ctx context.Context, typeSlug, callerAccount string) (string, error) {
	if f == nil || f.mode == config.AccountModeOff {
		return callerAccount, nil
	}
	if f.instanceScoped[typeSlug] || isInstanceWrite(ctx) {
		return InstanceAccountID, nil
	}
	if callerAccount != "" {
		return callerAccount, nil
	}
	if named := writeAccountFrom(ctx); named != "" {
		return named, nil
	}
	rail := writeRail(ctx)
	if f.mode == config.AccountModeShared {
		f.nameRail(ctx, "account fence: refused a write that names no account",
			rail, typeSlug, "mode", f.mode)
		return "", fmt.Errorf("%w: a %s written by %s", entities.ErrNoAccount, typeSlug, rail)
	}
	accounts, err := f.memberAccounts(ctx)
	if err != nil {
		return "", err
	}
	switch len(accounts) {
	case 0:
		// Nobody holds an account yet (a first start, or the write that
		// precedes the first account). There is no account to name; the next
		// sole-account adoption gives the record to the one account the
		// instance then holds. Core's own start runs none: the embedding
		// binary's start does (mini-me), or an operator runs
		// `maintenance assign-owner --sole-account`.
		f.armed.Store(false)
		f.nameRail(ctx, "account fence: a write names no account and the instance holds no account yet; "+
			"stored with none, for the next sole-account adoption",
			rail, typeSlug, "mode", f.mode)
		return "", nil
	case 1:
		f.nameRail(ctx, "account fence: a write names no account; stored under the instance's one account",
			rail, typeSlug, "mode", f.mode, "account", accounts[0])
		return accounts[0], nil
	default:
		f.nameRail(ctx, "account fence: refused a write that names no account, "+
			"because the instance holds more than one account",
			rail, typeSlug, "mode", f.mode, "accounts", len(accounts))
		return "", fmt.Errorf("%w: a %s written by %s, on an instance that holds %d accounts",
			entities.ErrNoAccount, typeSlug, rail, len(accounts))
	}
}

// nameRail logs a write that named no account. The first one a rail makes of
// a type, with a given outcome, is an ERROR: it is the line that tells an
// operator which rail to fix. The same rail's later writes are logged at
// debug, so one rail on a ticker does not fill the log or keep an error-level
// alert firing. The count is per process: a restart names each rail again.
func (f *AccountFence) nameRail(ctx context.Context, msg, rail, typeSlug string, kv ...any) {
	fields := append([]any{"rail", rail, "type", typeSlug}, kv...)
	if _, seen := f.named.LoadOrStore(msg+"\x00"+rail+"\x00"+typeSlug, struct{}{}); seen {
		f.logger.Debug(ctx, msg, fields...)
		return
	}
	f.logger.Error(ctx, msg, append(fields, "repeats", "logged at debug")...)
}

// SoleAccount returns the instance's one account with members, or "" when it
// holds none or more than one, with how many it holds.
func (f *AccountFence) SoleAccount(ctx context.Context) (string, int, error) {
	accounts, err := f.memberAccounts(ctx)
	if err != nil {
		return "", 0, err
	}
	if len(accounts) == 1 {
		return accounts[0], 1, nil
	}
	return "", len(accounts), nil
}

// otherAccountsProber is a fence reader that can say whether any record names
// an account outside a given set, and whether any account outside it exists
// (the gorm reader's HoldsRecordsOfOtherAccounts and HoldsOtherAccounts). It
// is a separate interface so the exported AccountFenceReader keeps its method
// set.
type otherAccountsProber interface {
	HoldsRecordsOfOtherAccounts(ctx context.Context, accounts []string) (bool, error)
	HoldsOtherAccounts(ctx context.Context, accounts []string) (bool, error)
}

// recordsHeldOnlyBy reports whether every record the instance holds belongs to
// account or to the instance itself, and no other account exists, so that one
// graph store holds no fact of any other account. Both are asked: a record can
// name an account that has no row (a pre-fence import), and an account can
// have graph facts but no record, because ResourceRepository.Delete removes a
// row at once and the graph's projection removes its facts later (Copilot
// review 6319607464 on wepala/weos#598). It answers false, never a guess, when
// account is empty or the reader cannot say.
func (f *AccountFence) recordsHeldOnlyBy(ctx context.Context, account string) (bool, error) {
	if f == nil || account == "" {
		return false, nil
	}
	p, ok := f.reader.(otherAccountsProber)
	if !ok {
		return false, nil
	}
	mine := []string{account, InstanceAccountID}
	other, err := p.HoldsOtherAccounts(ctx, mine)
	if err != nil || other {
		return false, err
	}
	other, err = p.HoldsRecordsOfOtherAccounts(ctx, mine)
	if err != nil {
		return false, err
	}
	return !other, nil
}

// SessionAccount resolves, once, the account a session with no signed-in
// person writes for — the stdio server, a CLI command. named is the account
// the operator gave; it must be one that has members, and ACCOUNT_MODE must
// not be off (ErrAccountModeOff: off gives no write an account, so the name
// would be ignored). With none given,
// ACCOUNT_MODE=single resolves the instance's one account, and every other
// case resolves none: a write is then judged by WriteAccount.
func (f *AccountFence) SessionAccount(ctx context.Context, named string) (string, error) {
	if f == nil {
		return "", nil
	}
	if f.mode == config.AccountModeOff {
		if named != "" {
			return "", fmt.Errorf("the account %s cannot be used: %w", named, ErrAccountModeOff)
		}
		return "", nil
	}
	if named != "" {
		accounts, err := f.memberAccounts(ctx)
		if err != nil {
			return "", err
		}
		for _, a := range accounts {
			if a == named {
				return named, nil
			}
		}
		return "", fmt.Errorf("no account with id %s has a member on this instance", named)
	}
	if f.mode != config.AccountModeSingle {
		return "", nil
	}
	sole, _, err := f.SoleAccount(ctx)
	return sole, err
}

func (f *AccountFence) memberAccounts(ctx context.Context) ([]string, error) {
	if f.reader == nil {
		return nil, fmt.Errorf("account fence: no reader for the instance's accounts (ACCOUNT_MODE=%s)", f.mode)
	}
	accounts, err := f.reader.AccountsWithMembers(ctx)
	if err != nil {
		return nil, fmt.Errorf("account fence: list the accounts that have members: %w", err)
	}
	return accounts, nil
}

// writeRail names where a write with no account came from: the name its rail
// gave with WithWriteRail, else the first calling function outside the
// resource service and this file.
func writeRail(ctx context.Context) string {
	if rail, _ := ctx.Value(writeRailKey{}).(string); rail != "" {
		return rail
	}
	pcs := make([]uintptr, 32)
	frames := runtime.CallersFrames(pcs[:runtime.Callers(2, pcs)])
	for {
		frame, more := frames.Next()
		if fn := frame.Function; fn != "" && !fenceInternalFrame(fn) {
			if i := strings.LastIndex(fn, "/"); i >= 0 {
				fn = fn[i+1:]
			}
			return fn
		}
		if !more {
			return "an unnamed rail"
		}
	}
}

func fenceInternalFrame(fn string) bool {
	const pkg = "github.com/wepala/weos/v3/application."
	if !strings.HasPrefix(fn, pkg) {
		return strings.HasPrefix(fn, "runtime.")
	}
	rest := strings.TrimPrefix(fn, pkg)
	return strings.HasPrefix(rest, "(*AccountFence).") || strings.HasPrefix(rest, "(*resourceService).") ||
		strings.HasPrefix(rest, "writeRail") || strings.HasPrefix(rest, "(*resourceTypeService).seedFixtures")
}
