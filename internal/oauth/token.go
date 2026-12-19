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

package oauth

import (
	"errors"
	"net/http"
	"time"

	"github.com/wepala/weos/v3/domain/entities"

	authapp "github.com/akeemphilbert/pericarp/pkg/auth/application"
	authrepos "github.com/akeemphilbert/pericarp/pkg/auth/domain/repositories"
	"github.com/labstack/echo/v4"
)

// accessTokenExpiresIn is the access token TTL in seconds, derived from
// the JWT provider's configured TTL.
var accessTokenExpiresIn = int(defaultAccessTokenTTL.Seconds())

type tokenResponse struct {
	AccessToken  string `json:"access_token"`
	TokenType    string `json:"token_type"`
	ExpiresIn    int    `json:"expires_in"`
	RefreshToken string `json:"refresh_token,omitempty"`
	Scope        string `json:"scope,omitempty"`
}

type tokenErrorResponse struct {
	Error       string `json:"error"`
	Description string `json:"error_description,omitempty"`
}

// Token returns a handler for the OAuth token endpoint.
// POST /oauth/token
//
// On a cell (WithAccountGate) both grants check the account the code or the
// refresh token names once the credential has validated, and before the code
// is marked exchanged or the refresh token is rotated or revoked: an account
// another cell holds is refused with 421, and nothing is written here.
func Token(
	jwtService authapp.JWTService,
	codeRepo AuthCodeRepository,
	refreshRepo RefreshTokenRepository,
	agentRepo authrepos.AgentRepository,
	accountRepo authrepos.AccountRepository,
	logger entities.Logger,
	opts ...HandlerOption,
) echo.HandlerFunc {
	options := newHandlerOptions(opts)
	return func(c echo.Context) error {
		// OAuth 2.0/2.1 §5.1: token responses must not be cached.
		c.Response().Header().Set("Cache-Control", "no-store")
		c.Response().Header().Set("Pragma", "no-cache")

		grantType := c.FormValue("grant_type")
		switch grantType {
		case "":
			return c.JSON(http.StatusBadRequest, tokenErrorResponse{
				Error:       "invalid_request",
				Description: "grant_type is required",
			})
		case "authorization_code":
			return handleAuthCodeGrant(c, jwtService, codeRepo, agentRepo, accountRepo, refreshRepo, logger, options)
		case "refresh_token":
			return handleRefreshGrant(c, jwtService, refreshRepo, agentRepo, accountRepo, logger, options)
		default:
			return c.JSON(http.StatusBadRequest, tokenErrorResponse{
				Error: "unsupported_grant_type",
			})
		}
	}
}

func handleAuthCodeGrant(
	c echo.Context,
	jwtService authapp.JWTService,
	codeRepo AuthCodeRepository,
	agentRepo authrepos.AgentRepository,
	accountRepo authrepos.AccountRepository,
	refreshRepo RefreshTokenRepository,
	logger entities.Logger,
	options handlerOptions,
) error {
	ctx := c.Request().Context()
	code := c.FormValue("code")
	codeVerifier := c.FormValue("code_verifier")
	clientID := c.FormValue("client_id")
	redirectURI := c.FormValue("redirect_uri")

	if code == "" || codeVerifier == "" || clientID == "" || redirectURI == "" {
		return c.JSON(http.StatusBadRequest, tokenErrorResponse{
			Error:       "invalid_request",
			Description: "code, code_verifier, client_id, and redirect_uri are required",
		})
	}

	authCode, err := codeRepo.FindByCode(ctx, code)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return c.JSON(http.StatusBadRequest, tokenErrorResponse{
				Error: "invalid_grant",
			})
		}
		logger.Error(ctx, "oauth token: code lookup failed",
			"code_hash", MaskCode(code), "error", err)
		return c.JSON(http.StatusInternalServerError, tokenErrorResponse{
			Error: "server_error",
		})
	}
	if authCode.Status != StatusIssued {
		logger.Warn(ctx, "oauth token: code not in issued state",
			"status", authCode.Status, "client", clientID)
		return c.JSON(http.StatusBadRequest, tokenErrorResponse{
			Error: "invalid_grant",
		})
	}
	if time.Now().After(authCode.ExpiresAt) {
		return c.JSON(http.StatusBadRequest, tokenErrorResponse{
			Error: "invalid_grant",
		})
	}
	// Verify client_id matches the code's client (OAuth 2.1 §4.1.3).
	if clientID != authCode.ClientID {
		logger.Warn(ctx, "oauth token: client_id mismatch",
			"expected", authCode.ClientID, "got", clientID)
		return c.JSON(http.StatusBadRequest, tokenErrorResponse{
			Error: "invalid_grant",
		})
	}
	if redirectURI != authCode.RedirectURI {
		return c.JSON(http.StatusBadRequest, tokenErrorResponse{
			Error: "invalid_grant",
		})
	}

	// Verify PKCE method matches what was stored at authorize-time.
	if authCode.CodeChallengeMethod != "S256" {
		logger.Warn(ctx, "oauth token: unsupported code_challenge_method on stored code",
			"client", authCode.ClientID, "method", authCode.CodeChallengeMethod)
		return c.JSON(http.StatusBadRequest, tokenErrorResponse{
			Error: "invalid_grant",
		})
	}
	challenge := authapp.GenerateCodeChallenge(codeVerifier)
	if challenge != authCode.CodeChallenge {
		logger.Warn(ctx, "oauth token: PKCE verification failed",
			"client", authCode.ClientID)
		return c.JSON(http.StatusBadRequest, tokenErrorResponse{
			Error: "invalid_grant",
		})
	}

	// A cell exchanges a code only for an account it holds; the code stays
	// unclaimed, so the cell that holds the account can exchange it.
	if refused, err := options.refused(c, authCode.AccountID); refused {
		return err
	}

	// Atomically claim the code (single-use enforcement). This must happen
	// before any heavy work (agent lookup, refresh token creation) so
	// concurrent requests for the same code cannot create duplicate refresh
	// tokens before one of them flips the status.
	if err := codeRepo.MarkExchanged(ctx, code); err != nil {
		if errors.Is(err, ErrNotFound) {
			return c.JSON(http.StatusBadRequest, tokenErrorResponse{
				Error: "invalid_grant",
			})
		}
		logger.Error(ctx, "oauth token: mark exchanged failed",
			"code_hash", MaskCode(code), "error", err)
		return c.JSON(http.StatusInternalServerError, tokenErrorResponse{
			Error: "server_error",
		})
	}

	// The person must still belong to the account at exchange time, not only
	// when they authorized (wm-aj2eb). A person removed in between gets no
	// token pair: a refresh token kept now would outlive the removal and mint
	// access again if they were added back, without a new authorization. The
	// code is already claimed, so a refused exchange cannot be retried. A
	// membership that cannot be read issues nothing.
	role, err := accountRepo.FindMemberRole(ctx, authCode.AccountID, authCode.AgentID)
	if err != nil {
		logger.Error(ctx, "oauth token: membership lookup failed",
			"agent", authCode.AgentID, "account", authCode.AccountID, "error", err)
		return c.JSON(http.StatusInternalServerError, tokenErrorResponse{
			Error: "server_error",
		})
	}
	if role == "" {
		logger.Warn(ctx, "oauth token: agent is no longer a member of the authorized account — issuing nothing",
			"agent", authCode.AgentID, "account", authCode.AccountID, "client", authCode.ClientID)
		return c.JSON(http.StatusBadRequest, tokenErrorResponse{
			Error: "invalid_grant",
		})
	}

	agent, err := agentRepo.FindByID(ctx, authCode.AgentID)
	if err != nil {
		logger.Error(ctx, "oauth token: agent lookup failed",
			"agent", authCode.AgentID, "error", err)
		return c.JSON(http.StatusInternalServerError, tokenErrorResponse{
			Error: "server_error",
		})
	}
	accounts, err := accountRepo.FindByMember(ctx, agent.GetID())
	if err != nil {
		logger.Error(ctx, "oauth token: account lookup failed",
			"agent", agent.GetID(), "error", err)
		return c.JSON(http.StatusInternalServerError, tokenErrorResponse{
			Error: "server_error",
		})
	}

	accessToken, err := jwtService.IssueToken(
		ctx, agent, accounts, authCode.AccountID, nil, connectorClaims())
	if err != nil {
		logger.Error(ctx, "oauth token: JWT issuance failed", "error", err)
		return c.JSON(http.StatusInternalServerError, tokenErrorResponse{
			Error: "server_error",
		})
	}

	rawRefresh, err := GenerateRefreshToken()
	if err != nil {
		logger.Error(ctx, "oauth token: refresh token generation failed",
			"agent", agent.GetID(), "client", authCode.ClientID, "error", err)
		return c.JSON(http.StatusInternalServerError, tokenErrorResponse{
			Error: "server_error",
		})
	}
	refreshToken := &OAuthRefreshToken{
		AgentID:   authCode.AgentID,
		AccountID: authCode.AccountID,
		ClientID:  authCode.ClientID,
		Scope:     authCode.Scope,
	}
	if err := refreshRepo.Create(ctx, refreshToken, rawRefresh); err != nil {
		logger.Error(ctx, "oauth token: refresh token creation failed",
			"error", err)
		return c.JSON(http.StatusInternalServerError, tokenErrorResponse{
			Error: "server_error",
		})
	}

	logger.Info(ctx, "oauth access token issued",
		"agent", agent.GetID(), "client", authCode.ClientID)

	return c.JSON(http.StatusOK, tokenResponse{
		AccessToken:  accessToken,
		TokenType:    "Bearer",
		ExpiresIn:    accessTokenExpiresIn,
		RefreshToken: rawRefresh,
		Scope:        authCode.Scope,
	})
}

func handleRefreshGrant(
	c echo.Context,
	jwtService authapp.JWTService,
	refreshRepo RefreshTokenRepository,
	agentRepo authrepos.AgentRepository,
	accountRepo authrepos.AccountRepository,
	logger entities.Logger,
	options handlerOptions,
) error {
	ctx := c.Request().Context()
	rawToken := c.FormValue("refresh_token")
	clientID := c.FormValue("client_id")
	if rawToken == "" || clientID == "" {
		return c.JSON(http.StatusBadRequest, tokenErrorResponse{
			Error:       "invalid_request",
			Description: "refresh_token and client_id are required",
		})
	}

	tokenHash := HashToken(rawToken)
	stored, err := refreshRepo.FindByTokenHash(ctx, tokenHash)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return c.JSON(http.StatusBadRequest, tokenErrorResponse{
				Error: "invalid_grant",
			})
		}
		logger.Error(ctx, "oauth refresh: token lookup failed", "error", err)
		return c.JSON(http.StatusInternalServerError, tokenErrorResponse{
			Error: "server_error",
		})
	}
	// A native sign-in's refresh token renews at POST /api/auth/refresh, into a
	// native token. This endpoint issues connector tokens, so it refuses one and
	// leaves it as it was: a caller holding it can renew the native session
	// there, and gets no connector token here (wm-lnimb).
	if IsNativeRefreshToken(stored) {
		logger.Warn(ctx, "oauth refresh: a native sign-in's refresh token was presented at the token endpoint — refused",
			"token", stored.ID, "agent", stored.AgentID)
		return c.JSON(http.StatusBadRequest, tokenErrorResponse{
			Error: "invalid_grant",
		})
	}
	// A cell renews only an account it holds, and writes nothing for another
	// one: not a rotation, not a revocation. The cell that holds the account
	// answers the same request in full.
	if refused, err := options.refused(c, stored.AccountID); refused {
		return err
	}
	if stored.Revoked {
		// Reuse of a revoked refresh token signals theft. Revoke the
		// entire token family to invalidate any tokens an attacker
		// rotated from the same chain.
		logger.Warn(ctx, "oauth refresh: revoked token reuse — revoking family",
			"token", stored.ID, "family", stored.FamilyID,
			"client", stored.ClientID, "agent", stored.AgentID)
		if err := refreshRepo.RevokeFamily(ctx, stored.FamilyID); err != nil {
			logger.Error(ctx, "oauth refresh: family revocation failed",
				"family", stored.FamilyID, "error", err)
		}
		return c.JSON(http.StatusBadRequest, tokenErrorResponse{
			Error: "invalid_grant",
		})
	}
	if time.Now().After(stored.ExpiresAt) {
		return c.JSON(http.StatusBadRequest, tokenErrorResponse{
			Error: "invalid_grant",
		})
	}
	// Verify client_id matches the refresh token's client (RFC 6749 §6).
	if clientID != stored.ClientID {
		logger.Warn(ctx, "oauth refresh: client_id mismatch",
			"expected", stored.ClientID, "got", clientID)
		return c.JSON(http.StatusBadRequest, tokenErrorResponse{
			Error: "invalid_grant",
		})
	}

	// The person must still belong to the account the connector was authorized
	// for (wm-mo1bp). A removed member's access token is refused on every route
	// with invalid_token, so a conformant connector refreshes; issuing it
	// another token for the same account would only repeat that forever. The
	// refresh token is revoked, so it stays refused if the person is added
	// back — a new authorization is the way in. A membership that cannot be
	// read issues nothing.
	role, err := accountRepo.FindMemberRole(ctx, stored.AccountID, stored.AgentID)
	if err != nil {
		logger.Error(ctx, "oauth refresh: membership lookup failed",
			"agent", stored.AgentID, "account", stored.AccountID, "error", err)
		return c.JSON(http.StatusInternalServerError, tokenErrorResponse{
			Error: "server_error",
		})
	}
	if role == "" {
		logger.Warn(ctx, "oauth refresh: agent is no longer a member of the account — revoking the refresh token",
			"token", stored.ID, "agent", stored.AgentID, "account", stored.AccountID, "client", stored.ClientID)
		// invalid_grant is final, so say it only once the token is revoked. A
		// revocation that could not be written leaves the token live; answer
		// server_error so the client retries and the revocation is tried again.
		if err := refreshRepo.Revoke(ctx, stored.ID); err != nil {
			logger.Error(ctx, "oauth refresh: revoking a removed member's refresh token failed",
				"token", stored.ID, "error", err)
			return c.JSON(http.StatusInternalServerError, tokenErrorResponse{
				Error: "server_error",
			})
		}
		return c.JSON(http.StatusBadRequest, tokenErrorResponse{
			Error: "invalid_grant",
		})
	}

	agent, err := agentRepo.FindByID(ctx, stored.AgentID)
	if err != nil {
		logger.Error(ctx, "oauth refresh: agent lookup failed",
			"agent", stored.AgentID, "error", err)
		return c.JSON(http.StatusInternalServerError, tokenErrorResponse{
			Error: "server_error",
		})
	}
	accounts, err := accountRepo.FindByMember(ctx, agent.GetID())
	if err != nil {
		logger.Error(ctx, "oauth refresh: account lookup failed",
			"agent", agent.GetID(), "error", err)
		return c.JSON(http.StatusInternalServerError, tokenErrorResponse{
			Error: "server_error",
		})
	}

	accessToken, err := jwtService.IssueToken(
		ctx, agent, accounts, stored.AccountID, nil, connectorClaims())
	if err != nil {
		logger.Error(ctx, "oauth refresh: JWT issuance failed", "error", err)
		return c.JSON(http.StatusInternalServerError, tokenErrorResponse{
			Error: "server_error",
		})
	}

	newRawRefresh, err := GenerateRefreshToken()
	if err != nil {
		logger.Error(ctx, "oauth refresh: refresh token generation failed",
			"token", stored.ID, "agent", agent.GetID(),
			"client", stored.ClientID, "error", err)
		return c.JSON(http.StatusInternalServerError, tokenErrorResponse{
			Error: "server_error",
		})
	}
	newRefresh := &OAuthRefreshToken{
		AgentID:   stored.AgentID,
		AccountID: stored.AccountID,
		ClientID:  stored.ClientID,
		FamilyID:  stored.FamilyID, // inherit family for theft detection
		Scope:     stored.Scope,
	}
	// Atomic rotation: revoke old + create new in a single DB transaction.
	// RevokeIfActive (WHERE revoked = false) prevents concurrent rotation:
	// only one request flips the row, the other gets ErrNotFound (treated
	// as token reuse). If new token creation fails, the revocation is
	// rolled back so the client retains its valid refresh token.
	if err := refreshRepo.Rotate(ctx, stored.ID, newRefresh, newRawRefresh); err != nil {
		if errors.Is(err, ErrNotFound) {
			return c.JSON(http.StatusBadRequest, tokenErrorResponse{
				Error: "invalid_grant",
			})
		}
		logger.Error(ctx, "oauth refresh: rotation failed",
			"token", stored.ID, "error", err)
		return c.JSON(http.StatusInternalServerError, tokenErrorResponse{
			Error: "server_error",
		})
	}

	logger.Info(ctx, "oauth access token refreshed",
		"agent", agent.GetID(), "client", stored.ClientID)

	return c.JSON(http.StatusOK, tokenResponse{
		AccessToken:  accessToken,
		TokenType:    "Bearer",
		ExpiresIn:    accessTokenExpiresIn,
		RefreshToken: newRawRefresh,
		Scope:        stored.Scope,
	})
}
