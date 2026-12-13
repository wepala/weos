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
	"strings"
	"sync"
	"testing"

	"github.com/wepala/weos/v3/domain/entities"
	"github.com/wepala/weos/v3/domain/repositories"
	"github.com/wepala/weos/v3/internal/config"

	"github.com/akeemphilbert/pericarp/pkg/auth"
	"go.uber.org/fx"
	"go.uber.org/fx/fxtest"
)

// fenceReader is the store the fence reads, staged by a test.
type fenceReader struct {
	accounts  []string
	ownerless int
}

func (r *fenceReader) AccountsWithMembers(context.Context) ([]string, error) { return r.accounts, nil }
func (r *fenceReader) CountOwnerless(context.Context) (int, error)           { return r.ownerless, nil }
func (r *fenceReader) FindOwnerless(context.Context, int) ([]repositories.OwnerlessResource, error) {
	return nil, nil
}
func (r *fenceReader) AccountTables(context.Context, string) ([]repositories.AccountTable, error) {
	return nil, nil
}

// errorLog records what the fence logged as an error.
type errorLog struct {
	mu    sync.Mutex
	lines []string
}

func (l *errorLog) Debug(context.Context, string, ...any) {}
func (l *errorLog) Info(context.Context, string, ...any)  {}
func (l *errorLog) Warn(context.Context, string, ...any)  {}
func (l *errorLog) Error(_ context.Context, msg string, kv ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	line := msg
	for i := 0; i+1 < len(kv); i += 2 {
		line += " " + kv[i].(string) + "=" + toString(kv[i+1])
	}
	l.lines = append(l.lines, line)
}

func toString(v any) string {
	switch v := v.(type) {
	case string:
		return v
	case error:
		return v.Error()
	}
	return "?"
}

func (l *errorLog) joined() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Join(l.lines, "\n")
}

var _ entities.Logger = (*errorLog)(nil)

func newFence(mode string, accounts ...string) (*AccountFence, *errorLog) {
	log := &errorLog{}
	fence := NewAccountFence(mode, &fenceReader{accounts: accounts}, log, map[string]bool{"settings": true})
	return fence, log
}

func TestAccountFence_OffLeavesAnAccountlessWriteAsItWas(t *testing.T) {
	fence, log := newFence(config.AccountModeOff, "acct-a", "acct-b")
	got, err := fence.WriteAccount(context.Background(), "note", "")
	if err != nil || got != "" {
		t.Fatalf("off: got (%q, %v), want an empty account and no error", got, err)
	}
	if got, _ := fence.WriteAccount(context.Background(), "settings", "acct-a"); got != "acct-a" {
		t.Fatalf("off: an instance-scoped type's account was changed to %q", got)
	}
	if log.joined() != "" {
		t.Fatalf("off logged: %s", log.joined())
	}
}

func TestAccountFence_SharedRefusesAnAccountlessWriteAndNamesTheRail(t *testing.T) {
	fence, log := newFence(config.AccountModeShared, "acct-a")
	ctx := WithWriteRail(context.Background(), "the paystub sweep")
	_, err := fence.WriteAccount(ctx, "note", "")
	if !errors.Is(err, entities.ErrNoAccount) {
		t.Fatalf("shared: got %v, want ErrNoAccount", err)
	}
	if !strings.Contains(log.joined(), "rail=the paystub sweep") {
		t.Fatalf("the log does not name the rail: %s", log.joined())
	}
}

func TestAccountFence_AnUnnamedRailIsNamedByItsCallingFunction(t *testing.T) {
	fence, log := newFence(config.AccountModeShared, "acct-a")
	if _, err := fence.WriteAccount(context.Background(), "note", ""); err == nil {
		t.Fatal("shared: an accountless write was not refused")
	}
	if !strings.Contains(log.joined(), "TestAccountFence_AnUnnamedRailIsNamedByItsCallingFunction") {
		t.Fatalf("the log does not name the calling function: %s", log.joined())
	}
}

func TestAccountFence_SingleStampsTheSoleAccountAndLogsTheRail(t *testing.T) {
	fence, log := newFence(config.AccountModeSingle, "acct-a")
	got, err := fence.WriteAccount(WithWriteRail(context.Background(), "the notifier"), "note", "")
	if err != nil || got != "acct-a" {
		t.Fatalf("single: got (%q, %v), want acct-a", got, err)
	}
	if !strings.Contains(log.joined(), "rail=the notifier") {
		t.Fatalf("the log does not name the rail: %s", log.joined())
	}
}

func TestAccountFence_SingleRefusesOnceTheInstanceHoldsASecondAccount(t *testing.T) {
	fence, _ := newFence(config.AccountModeSingle, "acct-a", "acct-b")
	if _, err := fence.WriteAccount(context.Background(), "note", ""); !errors.Is(err, entities.ErrNoAccount) {
		t.Fatalf("single with two accounts: got %v, want ErrNoAccount", err)
	}
}

func TestAccountFence_SingleWithNoAccountYetStoresTheWriteForTheNextAdoption(t *testing.T) {
	fence, log := newFence(config.AccountModeSingle)
	got, err := fence.WriteAccount(context.Background(), "note", "")
	if err != nil || got != "" {
		t.Fatalf("single with no account: got (%q, %v), want an empty account and no error", got, err)
	}
	if !strings.Contains(log.joined(), "holds no account yet") {
		t.Fatalf("the log does not say why the write has no account: %s", log.joined())
	}
}

func TestAccountFence_TheInstancesOwnRecordsAreNeverRefused(t *testing.T) {
	for _, mode := range []string{config.AccountModeSingle, config.AccountModeShared} {
		fence, log := newFence(mode, "acct-a", "acct-b")
		// An instance-scoped type, even when a signed-in person writes it.
		got, err := fence.WriteAccount(context.Background(), "settings", "acct-a")
		if err != nil || got != InstanceAccountID {
			t.Fatalf("%s: an instance-scoped type got (%q, %v), want the instance", mode, got, err)
		}
		// A preset fixture.
		got, err = fence.WriteAccount(WithInstanceWrite(context.Background()), "note", "")
		if err != nil || got != InstanceAccountID {
			t.Fatalf("%s: an instance write got (%q, %v), want the instance", mode, got, err)
		}
		if log.joined() != "" {
			t.Fatalf("%s logged an instance write as a forgotten account: %s", mode, log.joined())
		}
	}
}

func TestAccountFence_ANamedAccountIsKept(t *testing.T) {
	fence, log := newFence(config.AccountModeShared, "acct-a", "acct-b")
	if got, err := fence.WriteAccount(context.Background(), "note", "acct-b"); err != nil || got != "acct-b" {
		t.Fatalf("a caller's account: got (%q, %v)", got, err)
	}
	ctx := SystemForAccount(context.Background(), "acct-a", "")
	if got, err := fence.WriteAccount(ctx, "note", ""); err != nil || got != "acct-a" {
		t.Fatalf("SystemForAccount with no actor: got (%q, %v)", got, err)
	}
	if auth.AgentFromCtx(ctx) != nil {
		t.Fatal("SystemForAccount with no actor gave the context an identity, which would scope its reads")
	}
	withActor := auth.AgentFromCtx(SystemForAccount(context.Background(), "acct-a", "agent-1"))
	if withActor == nil || withActor.AgentID != "agent-1" || withActor.ActiveAccountID != "acct-a" {
		t.Fatalf("SystemForAccount with an actor: got %+v", withActor)
	}
	if log.joined() != "" {
		t.Fatalf("a named account was logged as forgotten: %s", log.joined())
	}
}

func TestAccountFence_ArmsOnlyWhenNoRecordIsWithoutAnAccount(t *testing.T) {
	reader := &fenceReader{accounts: []string{"acct-a"}, ownerless: 3}
	fence := NewAccountFence(config.AccountModeSingle, reader, &errorLog{}, nil)
	if fence.Armed() {
		t.Fatal("the fence is armed before any check")
	}
	if n, err := fence.Refresh(context.Background()); err != nil || n != 3 || fence.Armed() {
		t.Fatalf("with 3 ownerless records: n=%d err=%v armed=%v", n, err, fence.Armed())
	}
	reader.ownerless = 0
	if _, err := fence.Refresh(context.Background()); err != nil || !fence.Armed() {
		t.Fatalf("with none: err=%v armed=%v", err, fence.Armed())
	}
	off := NewAccountFence(config.AccountModeOff, &fenceReader{}, &errorLog{}, nil)
	if _, _ = off.Refresh(context.Background()); off.Armed() {
		t.Fatal("the fence armed in off mode")
	}
}

// probingReader answers the existence probe, and counts the calls to the
// count it stands in for.
type probingReader struct {
	fenceReader
	holds  bool
	counts int
}

func (r *probingReader) HasOwnerless(context.Context) (bool, error) { return r.holds, nil }
func (r *probingReader) CountOwnerless(ctx context.Context) (int, error) {
	r.counts++
	return r.fenceReader.CountOwnerless(ctx)
}

// Finding wm-zmp5op: the start arms the fence on every boot, and needs only
// whether anything is ownerless. With a reader that can probe, a clean
// instance is armed without a count; one that holds ownerless records is
// still counted, so the start's log can say how many.
func TestAccountFence_RefreshProbesBeforeItCounts(t *testing.T) {
	reader := &probingReader{fenceReader: fenceReader{accounts: []string{"acct-a"}}}
	fence := NewAccountFence(config.AccountModeSingle, reader, &errorLog{}, nil)
	if n, err := fence.Refresh(context.Background()); err != nil || n != 0 || !fence.Armed() {
		t.Fatalf("a clean instance: n=%d err=%v armed=%v, want armed with none", n, err, fence.Armed())
	}
	if reader.counts != 0 {
		t.Fatalf("a clean instance was counted %d time(s); the probe alone answers it", reader.counts)
	}
	reader.holds, reader.ownerless = true, 4
	if n, err := fence.Refresh(context.Background()); err != nil || n != 4 || fence.Armed() {
		t.Fatalf("an instance with 4 ownerless: n=%d err=%v armed=%v, want 4 and unarmed", n, err, fence.Armed())
	}
}

func TestAccountFence_SessionAccount(t *testing.T) {
	single, _ := newFence(config.AccountModeSingle, "acct-a")
	if got, err := single.SessionAccount(context.Background(), ""); err != nil || got != "acct-a" {
		t.Fatalf("single: got (%q, %v), want the sole account", got, err)
	}
	shared, _ := newFence(config.AccountModeShared, "acct-a", "acct-b")
	if got, err := shared.SessionAccount(context.Background(), ""); err != nil || got != "" {
		t.Fatalf("shared with no account named: got (%q, %v), want none", got, err)
	}
	if got, err := shared.SessionAccount(context.Background(), "acct-b"); err != nil || got != "acct-b" {
		t.Fatalf("shared with an account named: got (%q, %v)", got, err)
	}
	if _, err := shared.SessionAccount(context.Background(), "acct-zzz"); err == nil {
		t.Fatal("an account nobody holds was accepted")
	}
}

// Finding wm-pn5p3m: with ACCOUNT_MODE=off the fence gives no write an
// account, so an account an operator names would be checked and then ignored.
// The session refuses it instead.
func TestAccountFence_SessionAccount_OffRefusesANamedAccount(t *testing.T) {
	off, _ := newFence(config.AccountModeOff, "acct-a")
	if got, err := off.SessionAccount(context.Background(), ""); err != nil || got != "" {
		t.Fatalf("off with no account named: got (%q, %v), want none and no error", got, err)
	}
	_, err := off.SessionAccount(context.Background(), "acct-a")
	if !errors.Is(err, ErrAccountModeOff) {
		t.Fatalf("off with an account named: err = %v, want ErrAccountModeOff", err)
	}
	if !strings.Contains(err.Error(), "ACCOUNT_MODE") {
		t.Errorf("the refusal does not name the setting to change: %v", err)
	}
}

// levels records every line the fence logged, with its level.
type levels struct {
	mu    sync.Mutex
	lines []string
}

func (l *levels) add(level, msg string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, level+" "+msg)
}
func (l *levels) Debug(_ context.Context, msg string, _ ...any) { l.add("debug", msg) }
func (l *levels) Info(_ context.Context, msg string, _ ...any)  { l.add("info", msg) }
func (l *levels) Warn(_ context.Context, msg string, _ ...any)  { l.add("warn", msg) }
func (l *levels) Error(_ context.Context, msg string, _ ...any) { l.add("error", msg) }
func (l *levels) count(level string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	n := 0
	for _, line := range l.lines {
		if strings.HasPrefix(line, level+" ") {
			n++
		}
	}
	return n
}

// Finding wm-sts14p: one rail that forgot its account writes on every tick.
// It is named at ERROR once per process and type, and at debug after that.
func TestAccountFence_ARailIsNamedAtErrorOnceAndAtDebugAfterThat(t *testing.T) {
	log := &levels{}
	fence := NewAccountFence(config.AccountModeSingle, &fenceReader{accounts: []string{"acct-a"}}, log, nil)
	ticker := WithWriteRail(context.Background(), "the reminder ticker")
	for i := 0; i < 5; i++ {
		if got, err := fence.WriteAccount(ticker, "note", ""); err != nil || got != "acct-a" {
			t.Fatalf("write %d: got (%q, %v)", i, got, err)
		}
	}
	if log.count("error") != 1 || log.count("debug") != 4 {
		t.Fatalf("5 writes by one rail logged %d ERROR and %d debug lines, want 1 and 4:\n%s",
			log.count("error"), log.count("debug"), strings.Join(log.lines, "\n"))
	}
	// Another rail, and the same rail on another type, are each named once.
	if _, err := fence.WriteAccount(WithWriteRail(context.Background(), "the importer"), "note", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := fence.WriteAccount(ticker, "task", ""); err != nil {
		t.Fatal(err)
	}
	if log.count("error") != 3 {
		t.Fatalf("a second rail and a second type logged %d ERROR lines in all, want 3", log.count("error"))
	}
}

// A refusal is logged the same way: the caller gets the error every time.
func TestAccountFence_ARefusedRailIsNamedAtErrorOnce(t *testing.T) {
	log := &levels{}
	fence := NewAccountFence(config.AccountModeShared, &fenceReader{accounts: []string{"acct-a", "acct-b"}}, log, nil)
	ctx := WithWriteRail(context.Background(), "the reminder ticker")
	for i := 0; i < 3; i++ {
		if _, err := fence.WriteAccount(ctx, "note", ""); !errors.Is(err, entities.ErrNoAccount) {
			t.Fatalf("write %d: err = %v, want ErrNoAccount", i, err)
		}
	}
	if log.count("error") != 1 || log.count("debug") != 2 {
		t.Fatalf("3 refusals logged %d ERROR and %d debug lines, want 1 and 2", log.count("error"), log.count("debug"))
	}
}

// Finding wm-p5evrd: a server that only runs core never ran anything that
// armed the fence. Its start now counts the records with no account.
func TestProvideAccountFence_TheStartCountsTheRecordsWithNoAccount(t *testing.T) {
	cases := []struct {
		name      string
		mode      string
		ownerless int
		armed     bool
	}{
		{"every record is owned", config.AccountModeSingle, 0, true},
		{"a record names no account", config.AccountModeSingle, 2, false},
		{"off never arms", config.AccountModeOff, 0, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			lc := fxtest.NewLifecycle(t)
			fence, err := ProvideAccountFence(AccountFenceParams{
				Config:    config.Config{AccountMode: tc.mode},
				Reader:    &fenceReader{accounts: []string{"acct-a"}, ownerless: tc.ownerless},
				Logger:    &levels{},
				Lifecycle: lc,
			})
			if err != nil {
				t.Fatal(err)
			}
			if fence.Armed() {
				t.Fatal("the fence is armed before the start has counted anything")
			}
			lc.RequireStart()
			if fence.Armed() != tc.armed {
				t.Fatalf("after the start: armed = %v, want %v", fence.Armed(), tc.armed)
			}
		})
	}
}

// Copilot 4898122435: Config.Validate is never called on the start path, so
// an ACCOUNT_MODE nobody defined booted and was read as "single". The fence's
// provider refuses it, so the application does not start.
func TestProvideAccountFence_RefusesAnAccountModeNobodyDefined(t *testing.T) {
	_, err := ProvideAccountFence(AccountFenceParams{
		Config: config.Config{AccountMode: "shraed"},
		Reader: &fenceReader{accounts: []string{"acct-a"}},
		Logger: &levels{},
	})
	if !errors.Is(err, config.ErrInvalidAccountMode) {
		t.Fatalf("err = %v, want ErrInvalidAccountMode", err)
	}

	app := fx.New(
		fx.NopLogger,
		fx.Supply(config.Config{AccountMode: "shraed"}),
		fx.Provide(func() repositories.AccountFenceReader { return &fenceReader{} }),
		fx.Provide(func() entities.Logger { return &levels{} }),
		fx.Provide(ProvideAccountFence),
		fx.Invoke(func(*AccountFence) {}),
	)
	if err := app.Err(); !errors.Is(err, config.ErrInvalidAccountMode) {
		t.Fatalf("the application started with ACCOUNT_MODE=shraed: err = %v", err)
	}
}

// kvLog keeps each Info line with its fields.
type kvLog struct {
	levels
	infos []map[string]any
}

func (l *kvLog) Info(_ context.Context, msg string, kv ...any) {
	line := map[string]any{"msg": msg}
	for i := 0; i+1 < len(kv); i += 2 {
		if k, ok := kv[i].(string); ok {
			line[k] = kv[i+1]
		}
	}
	l.infos = append(l.infos, line)
}

// Finding wm-d52vj7: ACCOUNT_VISIBILITY decides whether the members of one
// account read each other's records, and its default (member) is the
// narrower one. The start says which visibility is in effect, and whether it
// was set or defaulted, whenever the mode is not off; off logs nothing.
func TestProvideAccountFence_LogsTheReadVisibilityInEffect(t *testing.T) {
	cases := []struct {
		name, mode, set, want, source string
	}{
		{"defaulted", config.AccountModeShared, "", config.AccountVisibilityMember, "default"},
		{"set", config.AccountModeSingle, config.AccountVisibilityAccount, config.AccountVisibilityAccount, "ACCOUNT_VISIBILITY"},
		{"off", config.AccountModeOff, "", "", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			log := &kvLog{}
			if _, err := ProvideAccountFence(AccountFenceParams{
				Config: config.Config{AccountMode: tc.mode, AccountVisibility: tc.set},
				Reader: &fenceReader{accounts: []string{"acct-a"}},
				Logger: log,
			}); err != nil {
				t.Fatal(err)
			}
			var found map[string]any
			for _, line := range log.infos {
				if _, ok := line["accountVisibility"]; ok {
					found = line
				}
			}
			if tc.mode == config.AccountModeOff {
				if found != nil {
					t.Fatalf("off logged a read visibility: %v", found)
				}
				return
			}
			if found == nil || found["accountVisibility"] != tc.want || found["source"] != tc.source || found["mode"] != tc.mode {
				t.Fatalf("the start logged %v, want accountVisibility=%s source=%s mode=%s", found, tc.want, tc.source, tc.mode)
			}
		})
	}
}
