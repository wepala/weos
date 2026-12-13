package middleware

import (
	"sync"

	"github.com/wepala/weos/v3/domain/entities"

	"github.com/akeemphilbert/pericarp/pkg/auth"
	authrepos "github.com/akeemphilbert/pericarp/pkg/auth/domain/repositories"
	"github.com/labstack/echo/v4"
)

const devAgentHeader = "X-Dev-Agent"

// devAccountHeader names the account a dev-mode request acts in. Dev mode has
// no session to switch, so this header is its way to change the account a
// person works in: it is honored only when the person is a member of it, and
// otherwise ignored, with one warning per person and account in a process.
const devAccountHeader = "X-Dev-Account"

// SoftAuth returns Echo middleware for dev mode (OAuth disabled).
// If the request carries an X-Dev-Agent header with a seeded user's email,
// the middleware resolves the user and injects auth.Identity into the context.
// If the header is absent, the request passes through anonymously.
// The request acts in the first account the user is a member of, or in the
// account an X-Dev-Account header names when the user is a member of it.
func SoftAuth(
	credRepo authrepos.CredentialRepository,
	agentRepo authrepos.AgentRepository,
	accountRepo authrepos.AccountRepository,
	logger entities.Logger,
) echo.MiddlewareFunc {
	// ignoredAccounts holds the person-and-account pairs whose ignored
	// X-Dev-Account was already logged, so a client that sends it on every
	// request logs it once.
	var ignoredAccounts sync.Map
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c echo.Context) error {
			email := c.Request().Header.Get(devAgentHeader)
			if email == "" {
				// In dev mode, default to the first seeded dev user so the
				// browser works without needing custom headers.
				email = "admin@weos.dev"
			}

			ctx := c.Request().Context()

			creds, err := credRepo.FindByEmail(ctx, email)
			if err != nil || len(creds) == 0 {
				logger.Warn(ctx, "soft-auth: no credential found for dev agent",
					"email", email)
				return next(c)
			}
			cred := creds[0]

			agent, err := agentRepo.FindByID(ctx, cred.AgentID())
			if err != nil {
				logger.Warn(ctx, "soft-auth: agent not found",
					"agentID", cred.AgentID(), "error", err)
				return next(c)
			}

			activeAccountID := ""
			var memberOf []string
			accounts, err := accountRepo.FindByMember(ctx, agent.GetID())
			if err == nil && len(accounts) > 0 {
				activeAccountID = accounts[0].GetID()
				for _, a := range accounts {
					memberOf = append(memberOf, a.GetID())
				}
			}
			// The account the request asks to act in, when the person is a
			// member of it.
			if want := c.Request().Header.Get(devAccountHeader); want != "" {
				honored := false
				for _, id := range memberOf {
					if id == want {
						activeAccountID, honored = want, true
						break
					}
				}
				// Not a member: the request acts in her own account, and says
				// so once, so the quiet fallback has a cause (finding wm-ezv5ob).
				if !honored {
					if _, seen := ignoredAccounts.LoadOrStore(agent.GetID()+"\x00"+want, struct{}{}); !seen {
						logger.Warn(ctx, "soft-auth: ignored "+devAccountHeader+": the dev agent is not a member of that account",
							"agentID", agent.GetID(), "account", want, "actingIn", activeAccountID)
					}
				}
			}

			identity := &auth.Identity{
				AgentID:         agent.GetID(),
				AccountIDs:      []string{activeAccountID},
				ActiveAccountID: activeAccountID,
			}
			authCtx := auth.ContextWithAgent(ctx, identity)
			c.SetRequest(c.Request().WithContext(authCtx))

			return next(c)
		}
	}
}
