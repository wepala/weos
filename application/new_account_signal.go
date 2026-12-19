package application

import (
	"context"
	"fmt"
	"strings"

	weosentities "github.com/wepala/weos/v3/domain/entities"
	"github.com/wepala/weos/v3/domain/repositories"

	authapp "github.com/akeemphilbert/pericarp/pkg/auth/application"
	"github.com/akeemphilbert/pericarp/pkg/auth/domain/entities"
	authrepos "github.com/akeemphilbert/pericarp/pkg/auth/domain/repositories"
)

// newAccountCtxKey is the context key under which the OAuth callback installs a
// *bool that FindOrCreateAgent flips to true for a first-time signup.
type newAccountCtxKey struct{}

// WithNewAccountFlag returns a context carrying flag, which a wrapped
// AuthenticationService will set to true when FindOrCreateAgent creates a brand
// new account (rather than matching an existing one). The OAuth callback uses
// this to append ?new_account=1 to its post-login redirect so the frontend can
// route first-time users into onboarding.
func WithNewAccountFlag(ctx context.Context, flag *bool) context.Context {
	return context.WithValue(ctx, newAccountCtxKey{}, flag)
}

// NewAccountFlagFromContext returns the flag pointer installed by
// WithNewAccountFlag, or nil if the caller didn't ask for the signal. The OAuth
// callback wrapper reads it after the login completes to decide whether to add
// the new-account marker to its redirect.
func NewAccountFlagFromContext(ctx context.Context) *bool {
	flag, _ := ctx.Value(newAccountCtxKey{}).(*bool)
	return flag
}

// newAccountSignalService decorates an AuthenticationService so the OAuth
// callback can distinguish a freshly created account from a returning login,
// and so every FindOrCreateAgent and every RegisterPassword holds the sign-in
// lock. On a cell (CELL_ID) those two and VerifyPassword also record the
// signed-in account on the cell when it has no cell yet. It embeds the wrapped
// service and overrides only those three methods; every other method passes
// straight through.
type newAccountSignalService struct {
	authapp.AuthenticationService
	credentials authrepos.CredentialRepository
	// lock is the SignInLock owner binding holds. Both OAuth callbacks — core's
	// /oauth/callback and pericarp's /api/auth/callback — write google and apple
	// credentials through FindOrCreateAgent, and password registration creates a
	// person through RegisterPassword, so each holds the same identity and email
	// keys as an asserted sign-in. Otherwise an assertion that read "nobody holds
	// this email" while one of them wrote the first credential for it would
	// create a second person. Optional; without it neither method holds anything.
	lock repositories.SignInLock
	// cell and cells, on a cell (CELL_ID), record on this cell every account
	// that signs in here and has no cell yet (decision 2B). Empty: nothing is
	// recorded. forget, when the partition caches, drops its cached answer for
	// an account just recorded. logger takes one warning per existing account
	// recorded at sign-in (the repair), and a debug line per new account.
	cell   string
	cells  repositories.AccountCells
	forget func(accountID string)
	logger weosentities.Logger
}

// recordNewAccountsOnCell has the authentication service record on this cell
// (CELL_ID) every account that signs in here with no cell recorded. An
// existing account recorded at sign-in logs a warning in logger; an account
// recorded as it is created does not. With no partition it changes nothing.
func recordNewAccountsOnCell(svc authapp.AuthenticationService, partition AccountPartition,
	cells repositories.AccountCells, logger weosentities.Logger) authapp.AuthenticationService {
	if s, ok := svc.(*newAccountSignalService); ok && partition != nil && partition.Cell() != "" {
		s.cell, s.cells, s.logger = partition.Cell(), cells, logger
		if s.logger == nil {
			s.logger = discardSignInLogs{}
		}
		if f, ok := partition.(interface{ Forget(accountID string) }); ok {
			s.forget = f.Forget
		}
	}
	return svc
}

// onCell reports whether this service records accounts on a cell.
func (s *newAccountSignalService) onCell() bool {
	return s.cells != nil && s.cell != ""
}

// recordOnCell records the account of a sign-in that succeeded on this cell,
// when no cell is recorded for it yet. An account already recorded keeps its
// cell, here or on another one: Record writes only when there is no record,
// so a sign-in never moves an account.
//
// The record cannot be written in the transaction that creates the person and
// the account, because pericarp creates them. So every successful sign-in
// writes it, not only the one that creates the account: if the write after a
// creation fails, that sign-in fails, and the next sign-in of the same person
// (an OAuth or asserted sign-in that finds the credential, or a password
// sign-in after a registration) records the account then. Without this an
// account whose first record failed would be refused, 421, on every cell for
// good. A failure is returned, so the sign-in never hands out a session the
// cells would refuse.
//
// This is the design, not a stopgap: an account the seed (weos account
// seed-cell) missed is recorded on the first cell it signs in on. created
// tells the two writes apart. When the sign-in created the account (a
// registration, or an OAuth or asserted sign-in that found no credential), the
// record is the normal one for a new account and logs at debug only. When it
// signed in an account that already existed, the record was missed (by the
// seed, or by a write that failed after the account was created), so the
// write logs one warning and the operator sees the account this cell took. A
// sign-in of an account already recorded writes nothing and logs nothing.
func (s *newAccountSignalService) recordOnCell(ctx context.Context, account *entities.Account, created bool) error {
	if !s.onCell() || account == nil || account.GetID() == "" {
		return nil
	}
	wrote, err := s.cells.Record(ctx, account.GetID(), s.cell)
	if err != nil {
		return fmt.Errorf("record the account on this cell: %w", err)
	}
	if !wrote {
		return nil
	}
	if created {
		s.logger.Debug(ctx, "this cell recorded the account it created",
			"account_id", account.GetID(), "cell_id", s.cell)
	} else {
		s.logger.Warn(ctx, "the account had no cell record; this cell recorded it at sign-in",
			"account_id", account.GetID(), "cell_id", s.cell)
	}
	if s.forget != nil {
		s.forget(account.GetID())
	}
	return nil
}

// FindOrCreateAgent holds the sign-in lock for the identity and its email,
// unless its caller already holds those keys (an asserted sign-in does), and
// then pre-checks whether a credential already exists for the incoming
// identity. The check is the same lookup FindOrCreateAgent does internally as
// its first step, so a fresh row means this call is about to create the
// account. Only the credential's existence determines the signal; the lookup
// error is discarded because the wrapped call immediately repeats the same
// query and will surface any real DB error itself (failing the login before
// the flag is ever consumed on the redirect path).
//
// The pre-check runs when a caller installed a flag via WithNewAccountFlag, and
// on a cell, where it tells recordOnCell whether this sign-in created the
// account. Elsewhere password and MCP login paths stay free of the extra query.
// For the cell a failed lookup counts as an existing account, so a missed
// record is never logged quietly.
func (s *newAccountSignalService) FindOrCreateAgent(ctx context.Context, userInfo authapp.UserInfo) (*entities.Agent, *entities.Credential, *entities.Account, error) {
	if s.lock != nil {
		keys := signInLockKeys(userInfo.Provider, userInfo.ProviderUserID, repositories.FoldCredentialEmail(userInfo.Email))
		if !signInKeysHeld(ctx, keys) {
			release, err := s.lock.Hold(ctx, keys...)
			if err != nil {
				return nil, nil, nil, fmt.Errorf("hold the sign-in lock: %w", err)
			}
			defer release()
			ctx = withSignInKeysHeld(ctx, keys)
		}
	}
	created := false
	flag := NewAccountFlagFromContext(ctx)
	if (flag != nil || s.onCell()) && s.credentials != nil {
		existing, lookupErr := s.credentials.FindByProvider(ctx, userInfo.Provider, userInfo.ProviderUserID)
		if flag != nil {
			*flag = existing == nil
		}
		created = lookupErr == nil && existing == nil
	}
	agent, cred, account, err := s.AuthenticationService.FindOrCreateAgent(ctx, userInfo)
	if err == nil {
		if recErr := s.recordOnCell(ctx, account, created); recErr != nil {
			return nil, nil, nil, recErr
		}
	}
	return agent, cred, account, err
}

// RegisterPassword holds the sign-in lock for the password identity and its
// email around the registration, which POST /auth/register and the account
// command call. Registration reads whether a password credential holds the
// email and then creates a person, so without the keys an asserted sign-in that
// read "nobody holds this email" in between would create a second person.
//
// The lock does not make registration look at other credentials: it still only
// refuses an email a password credential holds, so registering after an
// asserted sign-in for the same email creates a second person, lock or not. See
// docs/decisions/trusted-issuer-login-assertion.md, "Races".
func (s *newAccountSignalService) RegisterPassword(ctx context.Context, email, displayName, plaintext string) (*entities.Agent, *entities.Credential, *entities.Account, error) {
	if s.lock != nil {
		// The subject pericarp stores a password credential under.
		subject := strings.ToLower(strings.TrimSpace(email))
		release, err := s.lock.Hold(ctx, signInLockKeys(entities.ProviderPassword, subject, repositories.FoldCredentialEmail(email))...)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("hold the sign-in lock: %w", err)
		}
		defer release()
	}
	agent, cred, account, err := s.AuthenticationService.RegisterPassword(ctx, email, displayName, plaintext)
	if err == nil {
		// A registration that succeeds has created the person and the account.
		if recErr := s.recordOnCell(ctx, account, true); recErr != nil {
			return nil, nil, nil, recErr
		}
	}
	return agent, cred, account, err
}

// VerifyPassword is a password sign-in. On a cell it records the account the
// way the other sign-ins do (recordOnCell), so an account whose registration
// failed to record it is recorded by its first password sign-in. The account
// already existed, so a record written here is a repair and logs a warning.
func (s *newAccountSignalService) VerifyPassword(ctx context.Context, email, plaintext string) (*entities.Agent, *entities.Credential, *entities.Account, error) {
	agent, cred, account, err := s.AuthenticationService.VerifyPassword(ctx, email, plaintext)
	if err == nil {
		if recErr := s.recordOnCell(ctx, account, false); recErr != nil {
			return nil, nil, nil, recErr
		}
	}
	return agent, cred, account, err
}
