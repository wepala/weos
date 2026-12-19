package cli

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/url"
	"time"

	"github.com/labstack/echo/v4"

	apimw "github.com/wepala/weos/v3/api/middleware"
	"github.com/wepala/weos/v3/application"
	"github.com/wepala/weos/v3/domain/entities"

	authapp "github.com/akeemphilbert/pericarp/pkg/auth/application"
	authentities "github.com/akeemphilbert/pericarp/pkg/auth/domain/entities"
)

// authCallbackHandler wraps pericarp's OAuth callback so it works for every
// configured provider and signals first-time signups to the frontend.
//
// Two things the bare pericarp handler doesn't do on its own:
//
//   - Apple sign-in uses response_mode=form_post, so the authorization code and
//     state arrive as an HTTP POST body rather than GET query params. We copy
//     those fields onto the request's query string before delegating, so the
//     downstream handler (which reads r.URL.Query()) is provider-agnostic.
//
//   - We install a new-account flag in the request context (consumed by the
//     decorated AuthenticationService in application.newAccountSignalService).
//     When the callback creates a brand new account, we append ?new_account=1
//     to the redirect Location so the SPA can route the user into onboarding.
//
// The response is buffered so the redirect can be rewritten after the inner
// handler has run and the flag is known; on the JSON error path it's passed
// through untouched.
//
// On a cell (CELL_ID) cell is the sign-in check, and the AuthenticationService
// the inner handler was built with is decorated by withCallbackCellCheck. The
// decorated CreateSession checks the account the sign-in resolved before any
// session exists, and refuses one this cell does not hold. The wrapper then
// drops the inner handler's buffered error and answers the cell's refusal
// instead: 421 with X-Weos-Misdirected-Account naming the account, or 503 when
// the record cannot be read. No session row and no session cookie are made.
// With a nil cell nothing is checked.
func authCallbackHandler(inner http.HandlerFunc, cell apimw.CellHolds, logger entities.Logger) echo.HandlerFunc {
	return func(c echo.Context) error {
		r := c.Request()

		// Apple form_post: promote the posted code/state to query params so the
		// inner handler finds them where it expects.
		if r.Method == http.MethodPost {
			if err := r.ParseForm(); err == nil {
				q := r.URL.Query()
				for _, field := range []string{"code", "state", "error", "error_description"} {
					if v := r.PostForm.Get(field); v != "" {
						q.Set(field, v)
					}
				}
				r.URL.RawQuery = q.Encode()
			}
		}

		isNew := new(bool)
		r = r.WithContext(application.WithNewAccountFlag(r.Context(), isNew))
		refusal := &callbackCellRefusal{}
		r = r.WithContext(context.WithValue(r.Context(), callbackCellCtxKey{}, refusal))

		rec := &redirectCapturingWriter{header: http.Header{}}
		inner(rec, r)

		if refusal.refused && cell != nil {
			c.SetRequest(r)
			_, err := apimw.RefuseMisdirected(c, decidedCell{cell: cell.Cell(), err: refusal.err}, refusal.account, logger)
			return err
		}

		if *isNew {
			rec.appendRedirectQuery("new_account", "1")
		}
		return rec.flush(c.Response())
	}
}

// redirectCapturingWriter buffers a handler's response so a 3xx Location can be
// rewritten before anything reaches the client. It implements just enough of
// http.ResponseWriter for the callback's redirect-or-JSON-error responses.
type redirectCapturingWriter struct {
	header      http.Header
	status      int
	body        bytes.Buffer
	wroteHeader bool
}

// The inner callback only uses Header/WriteHeader/Write (via http.Redirect and
// a JSON error writer), so this minimal implementation is sufficient. The
// assertion pins that contract and fails the build if the interface drifts.
var _ http.ResponseWriter = (*redirectCapturingWriter)(nil)

func (w *redirectCapturingWriter) Header() http.Header { return w.header }

func (w *redirectCapturingWriter) WriteHeader(status int) {
	if !w.wroteHeader {
		w.status = status
		w.wroteHeader = true
	}
}

func (w *redirectCapturingWriter) Write(b []byte) (int, error) {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	return w.body.Write(b)
}

// appendRedirectQuery adds a query param to a buffered redirect's Location.
// It's a no-op when the response isn't a redirect or carries no Location, so a
// JSON error response is never mangled.
func (w *redirectCapturingWriter) appendRedirectQuery(key, value string) {
	if w.status < 300 || w.status >= 400 {
		return
	}
	loc := w.header.Get("Location")
	if loc == "" {
		return
	}
	u, err := url.Parse(loc)
	if err != nil {
		return
	}
	q := u.Query()
	q.Set(key, value)
	u.RawQuery = q.Encode()
	w.header.Set("Location", u.String())
}

// flush copies the buffered status, headers, and body to the real writer.
func (w *redirectCapturingWriter) flush(dst http.ResponseWriter) error {
	for key, values := range w.header {
		for _, v := range values {
			dst.Header().Add(key, v)
		}
	}
	if !w.wroteHeader {
		w.status = http.StatusOK
	}
	dst.WriteHeader(w.status)
	_, err := dst.Write(w.body.Bytes())
	return err
}

// errCallbackMisdirected stops pericarp's callback before it creates a session
// for an account this cell does not hold. The wrapper answers the refusal; the
// inner handler's own error answer is dropped.
var errCallbackMisdirected = errors.New("this cell does not hold the account the sign-in resolved")

// callbackCellCtxKey carries the *callbackCellRefusal the callback wrapper
// reads after the inner handler has run.
type callbackCellCtxKey struct{}

// callbackCellRefusal records a sign-in the cell check refused: the account,
// and the error when the record could not be read.
type callbackCellRefusal struct {
	refused bool
	account string
	err     error
}

// callbackCellCheck decorates the AuthenticationService pericarp's callback
// handlers are built with. Its CreateSession asks the cell about the account
// the sign-in resolved first, and creates no session for an account the cell
// does not hold. The check is a sign-in's (application.SignInCell): an account
// with no cell record is recorded on this cell, with one warning, and an
// account another cell holds is never moved. Every other method passes
// straight through.
type callbackCellCheck struct {
	authapp.AuthenticationService
	cell apimw.CellHolds
}

// withCallbackCellCheck decorates svc with the cell check of the browser OAuth
// callback. With a nil cell (no CELL_ID) it answers svc unchanged.
func withCallbackCellCheck(svc authapp.AuthenticationService, cell apimw.CellHolds) authapp.AuthenticationService {
	if cell == nil || svc == nil {
		return svc
	}
	return &callbackCellCheck{AuthenticationService: svc, cell: cell}
}

// CreateSession refuses, before anything is written, an account this cell does
// not hold, and records the refusal for the callback wrapper. A sign-in that
// resolved no account passes, as it does at the route checks.
func (s *callbackCellCheck) CreateSession(
	ctx context.Context, agentID, accountID, credentialID, ipAddress, userAgent string,
	duration time.Duration, opts ...authapp.AccountTrustOption,
) (*authentities.AuthSession, error) {
	if accountID != "" {
		holds, err := s.cell.Holds(ctx, accountID)
		if err != nil || !holds {
			if refusal, ok := ctx.Value(callbackCellCtxKey{}).(*callbackCellRefusal); ok {
				*refusal = callbackCellRefusal{refused: true, account: accountID, err: err}
			}
			return nil, errCallbackMisdirected
		}
	}
	return s.AuthenticationService.CreateSession(ctx, agentID, accountID, credentialID, ipAddress, userAgent, duration, opts...)
}

// decidedCell is a cell check whose answer is already known: the callback
// asked the cell once, inside CreateSession, and the refusal is written from
// that answer rather than from a second read.
type decidedCell struct {
	cell string
	err  error
}

func (d decidedCell) Cell() string { return d.cell }

func (d decidedCell) Holds(context.Context, string) (bool, error) { return false, d.err }
