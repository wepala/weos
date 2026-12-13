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
	"path/filepath"
	"strings"
	"testing"

	"github.com/wepala/weos/v3/domain/entities"
	"github.com/wepala/weos/v3/domain/repositories"
	"github.com/wepala/weos/v3/internal/config"

	"go.uber.org/fx"
	"gorm.io/gorm"
)

// decoratedResourceRepo stands for a downstream fx.Decorate around the
// resource repository: the event log cannot read the fence through it.
type decoratedResourceRepo struct {
	repositories.ResourceRepository
}

// eventLogStart is what one start of the application module left behind.
type eventLogStart struct {
	err    error                           // the app's construction error
	lines  []string                        // the error lines logged
	events repositories.EventLogRepository // nil unless asked and built
	db     *gorm.DB
}

// eventLogApp builds the application module in mode. decorate wraps the
// resource repository; asked populates the event log, as episodic recall
// does.
func eventLogApp(t *testing.T, mode string, decorate, asked bool) eventLogStart {
	t.Helper()
	log := &errorLog{}
	var events repositories.EventLogRepository
	var db *gorm.DB
	opts := []fx.Option{
		fx.NopLogger,
		Module(config.Config{DatabaseDSN: filepath.Join(t.TempDir(), "weos.db"), AccountMode: mode}, NewPresetRegistry()),
		fx.Decorate(func(entities.Logger) entities.Logger { return log }),
		fx.Populate(&db),
	}
	if decorate {
		opts = append(opts, fx.Decorate(func(r repositories.ResourceRepository) repositories.ResourceRepository {
			return decoratedResourceRepo{r}
		}))
	}
	if asked {
		opts = append(opts, fx.Populate(&events))
	}
	err := fx.New(opts...).Err()
	log.mu.Lock()
	defer log.mu.Unlock()
	return eventLogStart{err: err, lines: append([]string(nil), log.lines...), events: events, db: db}
}

func unfencedLines(lines []string) int {
	n := 0
	for _, l := range lines {
		if strings.Contains(l, "event log") {
			n++
		}
	}
	return n
}

// TestEventLogFence_SharedRefusesToStartUnfenced pins finding wm-8p9qjt: in
// ACCOUNT_MODE=shared an event log that cannot apply the account fence stops
// the start, because episodic recall would read every account's events.
func TestEventLogFence_SharedRefusesToStartUnfenced(t *testing.T) {
	got := eventLogApp(t, config.AccountModeShared, true, true)
	err, lines := got.err, got.lines
	if err == nil {
		t.Fatal("shared, an event log that cannot be fenced started, want a refusal")
	}
	if !strings.Contains(err.Error(), "event log") {
		t.Errorf("refusal = %v, want it to name the event log", err)
	}
	if unfencedLines(lines) != 1 {
		t.Errorf("error lines = %q, want one naming the event log", lines)
	}
}

// TestEventLogFence_SingleLogsAnErrorAndStarts pins that ACCOUNT_MODE=single
// starts as it does today, and says at ERROR that the log is not fenced.
func TestEventLogFence_SingleLogsAnErrorAndStarts(t *testing.T) {
	got := eventLogApp(t, config.AccountModeSingle, true, true)
	err, lines, events := got.err, got.lines, got.events
	if err != nil {
		t.Fatalf("single refused to start: %v", err)
	}
	if events == nil {
		t.Fatal("single built no event log")
	}
	if unfencedLines(lines) != 1 {
		t.Errorf("error lines = %q, want one naming the event log", lines)
	}
}

// TestEventLogFence_OffStartsSilently pins that ACCOUNT_MODE=off has no fence
// to miss: it starts and logs nothing about the event log.
func TestEventLogFence_OffStartsSilently(t *testing.T) {
	got := eventLogApp(t, config.AccountModeOff, true, true)
	err, lines := got.err, got.lines
	if err != nil {
		t.Fatalf("off refused to start: %v", err)
	}
	if n := unfencedLines(lines); n != 0 {
		t.Errorf("off logged %q, want nothing about the event log", lines)
	}
}

// TestEventLogFence_SharedFencesTheLog pins the ordinary start: shared, with
// core's own repositories, the event log applies the fence and starts.
func TestEventLogFence_SharedFencesTheLog(t *testing.T) {
	got := eventLogApp(t, config.AccountModeShared, false, true)
	err, lines, events := got.err, got.lines, got.events
	if err != nil {
		t.Fatalf("shared refused to start: %v", err)
	}
	f, ok := events.(interface{ Fenced() bool })
	if !ok || !f.Fenced() {
		t.Errorf("shared, the event log %T is not fenced", events)
	}
	if n := unfencedLines(lines); n != 0 {
		t.Errorf("shared logged %q, want nothing about the event log", lines)
	}
}

// TestEventLogFence_BuiltOnlyWhenAsked pins the nit of finding wm-8p9qjt: a
// command that never recalls an episode does not build the event log, so its
// index DDL does not run on the events table.
func TestEventLogFence_BuiltOnlyWhenAsked(t *testing.T) {
	got := eventLogApp(t, config.AccountModeShared, false, false)
	if got.err != nil {
		t.Fatal(got.err)
	}
	db := got.db
	var n int64
	if err := db.Raw("SELECT count(*) FROM sqlite_master WHERE type = 'index' AND name = 'idx_events_created_at'").
		Scan(&n).Error; err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Error("nothing asked for the event log, yet its index was built")
	}
}
