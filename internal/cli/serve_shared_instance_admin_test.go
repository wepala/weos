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

package cli

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/wepala/weos/v3/domain/entities"
	"github.com/wepala/weos/v3/internal/config"

	"go.uber.org/fx"
)

// wm-fhaf6h. On an instance that may hold many accounts (ACCOUNT_MODE=shared)
// with sign-in on, an unset INSTANCE_ADMIN_ACCOUNT would let the owner or admin
// of ANY account change the records the instance owns — and every person owns
// the account their first sign-in made. So serve refuses to start there, and
// says which variable to set. single keeps the warning and the fallback; off
// is untouched.

// signedInConfig is an instance with password sign-in in the given mode.
func signedInConfig(mode, instanceAdmin string) config.Config {
	cfg := config.Default()
	cfg.SessionSecret = bootOwnSecret
	cfg.PasswordAuthEnabled = true
	cfg.PasswordRegistrationEnabled = true
	cfg.AccountMode = mode
	cfg.InstanceAdminAccountID = instanceAdmin
	return cfg
}

func TestServe_SharedModeWithSignInRefusesToStartWithoutAnInstanceAdminAccount(t *testing.T) {
	for name, configured := range map[string]string{"unset": "", "spaces": "   "} {
		t.Run(name, func(t *testing.T) {
			cfg := signedInConfig(config.AccountModeShared, configured)
			dir := t.TempDir()
			cfg.DatabaseDSN = filepath.Join(dir, "weos.db")
			cfg.Storage.LocalPath = filepath.Join(dir, "uploads")
			cfg.LogLevel = "error"

			_, app, err := buildServer(cfg)
			if err == nil {
				if app != nil {
					_ = app.Stop(t.Context())
				}
				t.Fatal("ACCOUNT_MODE=shared with sign-in and no INSTANCE_ADMIN_ACCOUNT started; want serve to refuse")
			}
			if !errors.Is(err, config.ErrInstanceAdminAccountRequired) {
				t.Errorf("the refusal %v is not config.ErrInstanceAdminAccountRequired", err)
			}
			for _, want := range []string{"INSTANCE_ADMIN_ACCOUNT", "ACCOUNT_MODE=shared"} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("the refusal %q does not name %s", err, want)
				}
			}
		})
	}
}

func TestServe_SharedModeStartsWithAnInstanceAdminAccount(t *testing.T) {
	logs := &bootLogCapture{}
	bootServe(t, signedInConfig(config.AccountModeShared, schemaAdminAccount),
		fx.Decorate(func(entities.Logger) entities.Logger { return logs }))
	if got := logs.mentioning(schemaWarning); len(got) != 0 {
		t.Errorf("shared with an instance admin account logged %q; want no not-set warning", got)
	}
}

// With no sign-in there is one caller, the dev user, and serve ignores
// INSTANCE_ADMIN_ACCOUNT altogether, so shared mode does not ask for it.
func TestServe_SharedModeWithoutSignInStartsWithoutAnInstanceAdminAccount(t *testing.T) {
	cfg := config.Default()
	cfg.AccountMode = config.AccountModeShared
	bootServe(t, cfg)
}

// single and off keep what they did: they start, and with sign-in on they log
// the one warning that any signed-in account can change what all accounts share.
func TestServe_SingleAndOffModesStillStartWithTheWarning(t *testing.T) {
	for _, mode := range []string{config.AccountModeSingle, config.AccountModeOff, ""} {
		t.Run("mode="+mode, func(t *testing.T) {
			logs := &bootLogCapture{}
			bootServe(t, signedInConfig(mode, ""),
				fx.Decorate(func(entities.Logger) entities.Logger { return logs }))
			warned := logs.mentioning(schemaWarning)
			if len(warned) != 1 || !strings.HasPrefix(warned[0], "warn: ") {
				t.Fatalf("mode %q with sign-in and no instance admin account logged %q; want exactly one warning", mode, warned)
			}
		})
	}
}
