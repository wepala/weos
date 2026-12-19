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

package gorm

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/wepala/weos/v3/domain/entities"
	"github.com/wepala/weos/v3/domain/repositories"
	"github.com/wepala/weos/v3/infrastructure/models"

	"go.uber.org/fx"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// purgeChunk bounds every IN list the purge binds. SQLite caps bound
// parameters per statement (999 on older builds), so a large account is
// deleted in slices of this many ids rather than in one statement.
const purgeChunk = 500

// AccountErasureLocks is the GORM AccountErasureLocks.
type AccountErasureLocks struct {
	db *gorm.DB
}

// ProvideAccountErasureLocks supplies the lock repository. The table is
// migrated with the rest of the core models in ProvideGormDB.
func ProvideAccountErasureLocks(db *gorm.DB) repositories.AccountErasureLocks {
	return &AccountErasureLocks{db: db}
}

func (r *AccountErasureLocks) Lock(ctx context.Context, accountID, requestedBy string) error {
	if accountID == "" {
		return errors.New("account erasure: account id must not be empty")
	}
	// A re-run takes the lock it already holds; the first request's record
	// of who asked and when is kept.
	err := r.db.WithContext(ctx).Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "account_id"}},
		DoNothing: true,
	}).Create(&models.AccountErasure{
		AccountID:   accountID,
		RequestedBy: requestedBy,
		StartedAt:   time.Now(),
	}).Error
	if err != nil {
		return fmt.Errorf("account erasure: lock account %q: %w", accountID, err)
	}
	return nil
}

func (r *AccountErasureLocks) IsLocked(ctx context.Context, accountID string) (bool, error) {
	if accountID == "" {
		return false, nil
	}
	var count int64
	err := r.db.WithContext(ctx).Model(&models.AccountErasure{}).
		Where("account_id = ?", accountID).Count(&count).Error
	if err != nil {
		return false, fmt.Errorf("account erasure: read lock for %q: %w", accountID, err)
	}
	return count > 0, nil
}

// AccountPurger is the GORM AccountDataPurger.
//
// This is the one place in the tree that deletes event rows. Article I of
// the constitution names account erasure as its single exception and confines
// it here; nothing else holds this type, and nothing reachable from a unit of
// work calls it.
type AccountPurger struct {
	db      *gorm.DB
	projMgr repositories.ProjectionManager
	logger  entities.Logger
}

// ProvideAccountPurger supplies the purger for the erasure service.
func ProvideAccountPurger(params struct {
	fx.In
	DB      *gorm.DB
	ProjMgr repositories.ProjectionManager
	Logger  entities.Logger
}) repositories.AccountDataPurger {
	return &AccountPurger{db: params.DB, projMgr: params.ProjMgr, logger: params.Logger}
}

// NewAccountPurgerForTest builds a purger without fx wiring.
func NewAccountPurgerForTest(db *gorm.DB, projMgr repositories.ProjectionManager, logger entities.Logger) *AccountPurger {
	return &AccountPurger{db: db, projMgr: projMgr, logger: logger}
}

func (p *AccountPurger) Enumerate(ctx context.Context, accountID string) (*repositories.AccountEnumeration, error) {
	if accountID == "" {
		return nil, errors.New("account erasure: account id must not be empty")
	}
	db := p.db.WithContext(ctx)
	movedOut, err := movedOutOf(db, accountID)
	if err != nil {
		return nil, err
	}
	urns, err := ownResourceURNs(db, accountID, movedOut)
	if err != nil {
		return nil, err
	}
	var members int64
	if err := db.Table("account_members").Where("account_id = ?", accountID).Count(&members).Error; err != nil {
		return nil, fmt.Errorf("account erasure: count members of %q: %w", accountID, err)
	}
	return &repositories.AccountEnumeration{ResourceURNs: urns, Members: int(members)}, nil
}

// Purge deletes every row the account owns in one transaction. The order is
// the one the design record fixes: events and their parked copies first, then
// everything keyed by the account's resources, then the account's settings,
// connector access, authorization, memberships, the members who belonged to
// nothing else, and last the account row, its erasure lock and its cell
// record.
func (p *AccountPurger) Purge(ctx context.Context, accountID string) (*repositories.PurgeReport, error) {
	if accountID == "" {
		return nil, errors.New("account erasure: account id must not be empty")
	}
	report := &repositories.PurgeReport{}
	err := p.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// A gone account row with nothing else naming the account is a
		// deletion that already finished — the second of two that arrived
		// together, or a re-run — and is reported as such rather than
		// purged again to no effect (wm-4cysr). A gone row with rows still
		// naming the account is the orphan case, and those are purged.
		var rows int64
		if err := tx.Table("accounts").Where("id = ?", accountID).Count(&rows).Error; err != nil {
			return fmt.Errorf("account erasure: read the account row of %q: %w", accountID, err)
		}
		if rows == 0 {
			left, err := remains(tx, accountID)
			if err != nil {
				return err
			}
			if !left {
				return repositories.ErrNothingToPurge
			}
		}
		facts, err := p.gather(tx, accountID)
		if err != nil {
			return err
		}
		report.Members = len(facts.members)
		report.DeletedAgents = facts.deletedAgents

		steps := []func(*gorm.DB, *accountFacts, *repositories.PurgeReport) error{
			p.purgeEvents,
			purgeResourceIndexes,
			p.purgeProjections,
			purgeResources,
			purgeSettings,
			purgeConnectorAccess,
			purgeAuthorization,
			purgeIdentity,
			purgeAccountRow,
		}
		for _, step := range steps {
			if err := step(tx, facts, report); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return report, nil
}

// accountFacts is what the purge enumerates before it deletes anything. Every
// delete below works from these ids, never from a join made after an earlier
// step removed the rows the join would have needed.
type accountFacts struct {
	accountID     string
	members       []string
	deletedAgents []string
	credentials   []string // credential ids of the deleted agents
	// sessions is every session that goes: each one scoped to the account,
	// whoever holds it, and every session of the deleted agents.
	sessions []string
	// invites is every invitation that goes: the account's own, and any from
	// another account that names a deleted person by agent id or by email.
	invites      []string
	resourceURNs []string
	// historyResources is every resource the account's own resource events
	// name (Resource.* events whose payload names the account) that is not
	// in resourceURNs: one whose canonical row is gone, or still names the
	// account it was adopted from. Its events are deleted with the account's,
	// so its rows in a table that cannot name an account are deleted by id
	// with resourceURNs'. A resource whose history moved it out is left out.
	historyResources []string
	// aggregates is every aggregate whose events go: the account, its
	// resources, the aggregates that named it in a payload, and the auth
	// aggregates of the deleted agents. Events are deleted by this set and
	// only by this set, which is what keeps an event of a surviving aggregate
	// safe even when it shares a transaction with one of these.
	aggregates []string
}

func (p *AccountPurger) gather(tx *gorm.DB, accountID string) (*accountFacts, error) {
	facts := &accountFacts{accountID: accountID}
	aggregates := map[string]bool{accountID: true}

	if err := tx.Table("account_members").Where("account_id = ?", accountID).
		Pluck("agent_id", &facts.members).Error; err != nil {
		return nil, fmt.Errorf("account erasure: list members of %q: %w", accountID, err)
	}
	for _, agentID := range facts.members {
		var elsewhere int64
		err := tx.Table("account_members").
			Where("agent_id = ? AND account_id <> ?", agentID, accountID).Count(&elsewhere).Error
		if err != nil {
			return nil, fmt.Errorf("account erasure: read other memberships of %q: %w", agentID, err)
		}
		if elsewhere == 0 {
			facts.deletedAgents = append(facts.deletedAgents, agentID)
			aggregates[agentID] = true
		}
	}

	// A resource whose history moved it out of the account
	// (Resource.AccountAdopted, wm-c7xehr) is another account's now, even
	// though its Resource.Created still names this one. Its stream, its
	// triples, its grants and its index rows are never the erased account's
	// to delete (wm-myzy4t).
	movedOut, err := movedOutOf(tx, accountID)
	if err != nil {
		return nil, err
	}

	urns, err := ownResourceURNs(tx, accountID, movedOut)
	if err != nil {
		return nil, err
	}
	for _, urn := range urns {
		facts.resourceURNs = append(facts.resourceURNs, urn)
		aggregates[urn] = true
	}

	// Aggregates that named the account in an event payload: resources whose
	// rows are already gone, and triple aggregates. Enumerated by the payload
	// column so a store that arrived without its projections still purges.
	var named []string
	if err := tx.Table("events").Where(payloadAccountClause(tx), accountID).
		Distinct().Pluck("aggregate_id", &named).Error; err != nil {
		return nil, fmt.Errorf("account erasure: enumerate events naming %q: %w", accountID, err)
	}
	for _, id := range named {
		if movedOut[id] {
			continue
		}
		aggregates[id] = true
	}
	// The resources among them. Only a Resource.* event counts: an auth
	// aggregate that names the account — a surviving member's — is no
	// resource, and its row in a table shared by name must never be deleted
	// by id.
	var namedResources []string
	if err := tx.Table("events").Where(payloadAccountClause(tx), accountID).
		Where("event_type LIKE ?", "Resource.%").
		Distinct().Pluck("aggregate_id", &namedResources).Error; err != nil {
		return nil, fmt.Errorf("account erasure: enumerate resource events naming %q: %w", accountID, err)
	}
	own := make(map[string]bool, len(facts.resourceURNs))
	for _, urn := range facts.resourceURNs {
		own[urn] = true
	}
	for _, id := range namedResources {
		if !movedOut[id] && !own[id] {
			facts.historyResources = append(facts.historyResources, id)
		}
	}

	// Every session scoped to the account goes, a surviving member's included
	// (wm-1lbdz). A session event names its account as `account_id`, not as
	// the `AccountID` the payload clause reads, so the rows are the index.
	if err := tx.Table("auth_sessions").Where("account_id = ?", accountID).
		Pluck("id", &facts.sessions).Error; err != nil {
		return nil, fmt.Errorf("account erasure: list sessions of %q: %w", accountID, err)
	}
	if len(facts.deletedAgents) > 0 {
		var err error
		if facts.credentials, err = pluckByChunk(tx, "credentials", "id", "agent_id", facts.deletedAgents); err != nil {
			return nil, fmt.Errorf("account erasure: list credentials of deleted agents: %w", err)
		}
		passwordCredentials, err := pluckByChunk(tx, "password_credentials", "id", "credential_id", facts.credentials)
		if err != nil {
			return nil, fmt.Errorf("account erasure: list password credentials of deleted agents: %w", err)
		}
		sessions, err := pluckByChunk(tx, "auth_sessions", "id", "agent_id", facts.deletedAgents)
		if err != nil {
			return nil, fmt.Errorf("account erasure: list sessions of deleted agents: %w", err)
		}
		facts.sessions = append(facts.sessions, sessions...)
		for _, id := range facts.credentials {
			aggregates[id] = true
		}
		for _, id := range passwordCredentials {
			aggregates[id] = true
		}
	}
	for _, id := range facts.sessions {
		aggregates[id] = true
	}

	// The account's own invitations, and — because an invitation into
	// another account names the person by the skeleton agent it minted and
	// by their email — any from another account that names a deleted person
	// either way. Left behind, the first dangles and the second keeps the
	// email after everything else is gone (wm-i2oni).
	if err := tx.Table("invites").Where("account_id = ?", accountID).Pluck("id", &facts.invites).Error; err != nil {
		return nil, fmt.Errorf("account erasure: list invites of %q: %w", accountID, err)
	}
	if len(facts.deletedAgents) > 0 {
		byAgent, err := pluckByChunk(tx, "invites", "id", "invitee_agent_id", facts.deletedAgents)
		if err != nil {
			return nil, fmt.Errorf("account erasure: list invites naming deleted agents: %w", err)
		}
		facts.invites = append(facts.invites, byAgent...)
		var emails []string
		if err := forEachChunk(facts.deletedAgents, func(chunk []string) error {
			var found []string
			if err := tx.Table("credentials").Where("agent_id IN ? AND email <> ''", chunk).Distinct().Pluck("email", &found).Error; err != nil {
				return err
			}
			emails = append(emails, found...)
			return nil
		}); err != nil {
			return nil, fmt.Errorf("account erasure: list emails of deleted agents: %w", err)
		}
		byEmail, err := pluckByChunk(tx, "invites", "id", "email", emails)
		if err != nil {
			return nil, fmt.Errorf("account erasure: list invites naming deleted emails: %w", err)
		}
		facts.invites = append(facts.invites, byEmail...)
	}
	for _, id := range facts.invites {
		aggregates[id] = true
	}

	facts.aggregates = make([]string, 0, len(aggregates))
	for id := range aggregates {
		facts.aggregates = append(facts.aggregates, id)
	}
	return facts, nil
}

// purgeEvents deletes the events of the aggregates being deleted, and the
// parked copies of those events. This is the Article I exception.
//
// The sweep by shared transaction the design record describes is bounded
// here to aggregates being deleted, which makes it the same set as deleting
// by aggregate id: an event that shares a transaction with one of the
// account's events but belongs to an aggregate that survives — a person
// shared between two accounts, an invite flow — is never taken.
func (p *AccountPurger) purgeEvents(tx *gorm.DB, facts *accountFacts, report *repositories.PurgeReport) error {
	parked := tx.Migrator().HasTable("parked_events")
	return forEachChunk(facts.aggregates, func(chunk []string) error {
		if parked {
			err := tx.Exec("DELETE FROM parked_events WHERE event_id IN (SELECT id FROM events WHERE aggregate_id IN ?)", chunk).Error
			if err != nil {
				return fmt.Errorf("account erasure: delete parked events: %w", err)
			}
		}
		res := tx.Table("events").Where("aggregate_id IN ?", chunk).Delete(map[string]any{})
		if res.Error != nil {
			return fmt.Errorf("account erasure: delete events: %w", res.Error)
		}
		report.Events += int(res.RowsAffected)
		return nil
	})
}

// purgeResourceIndexes removes what is keyed by the account's resource URNs:
// event references, permissions, triples, the lexical index, and memory
// consolidation's journal rows (plans hold statements distilled from the
// account's notes).
//
// The journal rows are deleted by every aggregate being deleted, not only by
// the resource URNs: a resource whose projection row is already gone is not
// in resourceURNs, but its events name the account, so it is in aggregates —
// and its plan must go with its events. aggregates leaves out a resource whose
// history moved it to another account, so that account's plans stay.
func purgeResourceIndexes(tx *gorm.DB, facts *accountFacts, _ *repositories.PurgeReport) error {
	search := tx.Migrator().HasTable("resource_search")
	if tx.Migrator().HasTable(consolidationJournalTable) {
		if err := forEachChunk(facts.aggregates, func(chunk []string) error {
			return tx.Exec("DELETE FROM "+consolidationJournalTable+" WHERE resource_id IN ?", chunk).Error
		}); err != nil {
			return fmt.Errorf("account erasure: delete consolidation plans: %w", err)
		}
	}
	return forEachChunk(facts.resourceURNs, func(chunk []string) error {
		if err := tx.Exec("DELETE FROM event_references WHERE resource_urn IN ?", chunk).Error; err != nil {
			return fmt.Errorf("account erasure: delete event references: %w", err)
		}
		if err := tx.Exec("DELETE FROM resource_permissions WHERE resource_id IN ?", chunk).Error; err != nil {
			return fmt.Errorf("account erasure: delete resource permissions: %w", err)
		}
		if err := tx.Exec("DELETE FROM triples WHERE subject IN ?", chunk).Error; err != nil {
			return fmt.Errorf("account erasure: delete triples: %w", err)
		}
		if search {
			if err := tx.Exec("DELETE FROM resource_search WHERE id IN ?", chunk).Error; err != nil {
				return fmt.Errorf("account erasure: delete lexical index rows: %w", err)
			}
		}
		return nil
	})
}

// purgeProjections deletes the account's rows from every projection table,
// including the ancestor tables a subclassed type also projects into. Every
// installed type is visited rather than only the types the account used, so
// a row a projector wrote under a type the account never named directly is
// still found.
//
// A row is the account's when its account_id says so, or when its id is the
// id of one of the account's resources. The second rule is what erases from a
// table that cannot name an account: one with no account_id column (a system
// table a type's projection shares by name, or an old table never
// reconciled), and one whose account_id was added later and holds no value in
// the rows written before it. It runs only on such a table. The ids are the
// account's resources by their canonical row and by their events
// (accountFacts.historyResources), since the events go in this purge too.
func (p *AccountPurger) purgeProjections(tx *gorm.DB, facts *accountFacts, report *repositories.PurgeReport) error {
	var slugs []string
	if err := tx.Unscoped().Model(&models.ResourceType{}).Pluck("slug", &slugs).Error; err != nil {
		return fmt.Errorf("account erasure: list resource types: %w", err)
	}
	ctx := tx.Statement.Context
	byIDs := append(append([]string{}, facts.resourceURNs...), facts.historyResources...)
	done := map[string]bool{}
	for _, slug := range slugs {
		table := p.projMgr.TableName(slug)
		if done[table] || !tx.Migrator().HasTable(table) {
			continue
		}
		done[table] = true
		hasAccount := columnExists(ctx, tx, p.logger, table, "account_id")
		hasID := columnExists(ctx, tx, p.logger, table, "id")
		if !hasAccount && !hasID {
			// Neither rule can find a row here. The table is not silently
			// passed over: the report names it, and the caller reports the
			// erasure as incomplete.
			p.logger.Error(ctx, "account erasure: a projection table has neither an account_id nor an id column, "+
				"so the account's rows in it could not be found; "+repositories.UnaddressedTableRemedy,
				"table", table, "slug", slug)
			if !slices.Contains(report.SkippedTables, table) {
				report.SkippedTables = append(report.SkippedTables, table)
			}
			continue
		}
		byID := hasID
		if hasAccount {
			if err := tx.Table(table).Where("account_id = ?", facts.accountID).Delete(map[string]any{}).Error; err != nil {
				return fmt.Errorf("account erasure: delete from %s: %w", table, err)
			}
			if hasID {
				var unfilled []string
				if err := tx.Table(table).Select("id").Where("account_id IS NULL OR account_id = ''").
					Limit(1).Scan(&unfilled).Error; err != nil {
					return fmt.Errorf("account erasure: look for rows with no account in %s: %w", table, err)
				}
				byID = len(unfilled) > 0
			}
		}
		if !byID {
			continue
		}
		if err := forEachChunk(byIDs, func(chunk []string) error {
			return tx.Table(table).Where("id IN ?", chunk).Delete(map[string]any{}).Error
		}); err != nil {
			return fmt.Errorf("account erasure: delete from %s by resource: %w", table, err)
		}
	}
	return nil
}

func purgeResources(tx *gorm.DB, facts *accountFacts, report *repositories.PurgeReport) error {
	res := tx.Unscoped().Where("account_id = ?", facts.accountID).Delete(&models.Resource{})
	if res.Error != nil {
		return fmt.Errorf("account erasure: delete resources: %w", res.Error)
	}
	report.Resources = int(res.RowsAffected)
	return nil
}

func purgeSettings(tx *gorm.DB, facts *accountFacts, _ *repositories.PurgeReport) error {
	if err := tx.Where("account_id = ?", facts.accountID).Delete(&models.BehaviorSettings{}).Error; err != nil {
		return fmt.Errorf("account erasure: delete behavior settings: %w", err)
	}
	if err := tx.Where("account_id = ?", facts.accountID).Delete(&models.FeatureGrant{}).Error; err != nil {
		return fmt.Errorf("account erasure: delete feature grants: %w", err)
	}
	err := tx.Where("scope_type = ? AND scope_id = ?", repositories.FeatureScopeAccount, facts.accountID).
		Delete(&models.FeatureSetting{}).Error
	if err != nil {
		return fmt.Errorf("account erasure: delete feature settings: %w", err)
	}
	// The record of the background work done for the account (job leases).
	if tx.Migrator().HasTable(&models.JobLease{}) {
		if err := tx.Where("account_id = ?", facts.accountID).Delete(&models.JobLease{}).Error; err != nil {
			return fmt.Errorf("account erasure: delete job leases: %w", err)
		}
	}
	return nil
}

// purgeConnectorAccess deletes the authorization codes and refresh tokens
// that grant access to the account or belong to a deleted agent, then the
// registrations those named — but a registration only when no code or token
// from any account still names it. A client registers before anyone signs
// in, so the row names no account of its own; it is shared for as long as
// anybody's token points at it.
func purgeConnectorAccess(tx *gorm.DB, facts *accountFacts, _ *repositories.PurgeReport) error {
	for _, table := range []string{"oauth_authorization_codes", "oauth_refresh_tokens"} {
		if !tx.Migrator().HasTable(table) {
			return nil
		}
	}
	clients := map[string]bool{}
	collect := func(table string, where string, args ...any) error {
		var ids []string
		if err := tx.Table(table).Where(where, args...).Distinct().Pluck("client_id", &ids).Error; err != nil {
			return fmt.Errorf("account erasure: list clients named by %s: %w", table, err)
		}
		for _, id := range ids {
			clients[id] = true
		}
		return tx.Table(table).Where(where, args...).Delete(map[string]any{}).Error
	}
	for _, table := range []string{"oauth_authorization_codes", "oauth_refresh_tokens"} {
		if err := collect(table, "account_id = ?", facts.accountID); err != nil {
			return fmt.Errorf("account erasure: delete %s of the account: %w", table, err)
		}
		if err := forEachChunk(facts.deletedAgents, func(chunk []string) error {
			return collect(table, "agent_id IN ?", chunk)
		}); err != nil {
			return fmt.Errorf("account erasure: delete %s of deleted agents: %w", table, err)
		}
	}
	for clientID := range clients {
		var remaining int64
		err := tx.Raw("SELECT (SELECT COUNT(*) FROM oauth_authorization_codes WHERE client_id = ?) + "+
			"(SELECT COUNT(*) FROM oauth_refresh_tokens WHERE client_id = ?)", clientID, clientID).Scan(&remaining).Error
		if err != nil {
			return fmt.Errorf("account erasure: count what still names client %q: %w", clientID, err)
		}
		if remaining > 0 {
			continue
		}
		if err := tx.Table("oauth_clients").Where("client_id = ?", clientID).Delete(map[string]any{}).Error; err != nil {
			return fmt.Errorf("account erasure: delete client %q: %w", clientID, err)
		}
	}
	return nil
}

// purgeAuthorization removes the casbin grouping policies whose domain is the
// account, and reports them: the running process's enforcer keeps its own
// copy of every grouping it has loaded, and only the caller can reach that
// (wm-wrnzb). The table is the casbin gorm adapter's; it is read by name so
// this package takes no dependency on the adapter, and skipped when an
// instance never created it.
func purgeAuthorization(tx *gorm.DB, facts *accountFacts, report *repositories.PurgeReport) error {
	if !tx.Migrator().HasTable("casbin_rule") {
		return nil
	}
	var rows []struct {
		V0 string
		V1 string
	}
	if err := tx.Table("casbin_rule").Select("v0, v1").Where("ptype = 'g' AND v2 = ?", facts.accountID).
		Scan(&rows).Error; err != nil {
		return fmt.Errorf("account erasure: list grouping policies: %w", err)
	}
	for _, row := range rows {
		report.Groupings = append(report.Groupings, repositories.AccountGrouping{AgentID: row.V0, RoleID: row.V1})
	}
	if err := tx.Exec("DELETE FROM casbin_rule WHERE ptype = 'g' AND v2 = ?", facts.accountID).Error; err != nil {
		return fmt.Errorf("account erasure: delete grouping policies: %w", err)
	}
	return nil
}

// purgeIdentity removes the invitations and sessions gathered above, the
// account's memberships, then the credentials and agent rows of the members
// who go with it. Every session scoped to the account goes, whoever holds
// it (wm-1lbdz): a member who belongs to another account keeps their agent,
// their credentials and their sessions in that other account, and the one
// they held here is refused from now on as any session that no longer
// exists is, which is what tells their app to sign them in again.
func purgeIdentity(tx *gorm.DB, facts *accountFacts, _ *repositories.PurgeReport) error {
	if err := forEachChunk(facts.invites, func(chunk []string) error {
		return tx.Table("invites").Where("id IN ?", chunk).Delete(map[string]any{}).Error
	}); err != nil {
		return fmt.Errorf("account erasure: delete invites: %w", err)
	}
	if err := forEachChunk(facts.sessions, func(chunk []string) error {
		return tx.Table("auth_sessions").Where("id IN ?", chunk).Delete(map[string]any{}).Error
	}); err != nil {
		return fmt.Errorf("account erasure: delete sessions: %w", err)
	}
	if err := tx.Table("account_members").Where("account_id = ?", facts.accountID).Delete(map[string]any{}).Error; err != nil {
		return fmt.Errorf("account erasure: delete memberships: %w", err)
	}
	if err := forEachChunk(facts.credentials, func(chunk []string) error {
		return tx.Table("password_credentials").Where("credential_id IN ?", chunk).Delete(map[string]any{}).Error
	}); err != nil {
		return fmt.Errorf("account erasure: delete password credentials: %w", err)
	}
	if err := forEachChunk(facts.deletedAgents, func(chunk []string) error {
		if err := tx.Table("credentials").Where("agent_id IN ?", chunk).Delete(map[string]any{}).Error; err != nil {
			return err
		}
		return tx.Table("agents").Where("id IN ?", chunk).Delete(map[string]any{}).Error
	}); err != nil {
		return fmt.Errorf("account erasure: delete agents: %w", err)
	}
	return nil
}

func purgeAccountRow(tx *gorm.DB, facts *accountFacts, _ *repositories.PurgeReport) error {
	if err := tx.Where("account_id = ?", facts.accountID).Delete(&models.AccountErasure{}).Error; err != nil {
		return fmt.Errorf("account erasure: delete the erasure lock: %w", err)
	}
	// The account -> cell record of a partitioned instance (CELL_ID): the
	// account's id, its cell and when it was recorded or moved.
	if tx.Migrator().HasTable(&models.AccountCell{}) {
		if err := tx.Where("account_id = ?", facts.accountID).Delete(&models.AccountCell{}).Error; err != nil {
			return fmt.Errorf("account erasure: delete the account's cell record: %w", err)
		}
	}
	if err := tx.Table("accounts").Where("id = ?", facts.accountID).Delete(map[string]any{}).Error; err != nil {
		return fmt.Errorf("account erasure: delete the account row: %w", err)
	}
	return nil
}

func (p *AccountPurger) Remains(ctx context.Context, accountID string) (bool, error) {
	if accountID == "" {
		return false, nil
	}
	return remains(p.db.WithContext(ctx), accountID)
}

// remains reports whether any row still names the account: the account row
// itself, an event by payload or aggregate, a resource, a membership, an
// invite, a cell record. It is the predicate the purge and the erasure share,
// so what one calls left over the other sweeps.
func remains(db *gorm.DB, accountID string) (bool, error) {
	checks := []struct {
		table string
		where string
	}{
		{"accounts", "id = ?"},
		{"resources", "account_id = ?"},
		{"account_members", "account_id = ?"},
		{"invites", "account_id = ?"},
	}
	if db.Migrator().HasTable(&models.AccountCell{}) {
		checks = append(checks, struct {
			table string
			where string
		}{models.AccountCell{}.TableName(), "account_id = ?"})
	}
	for _, check := range checks {
		var n int64
		if err := db.Table(check.table).Where(check.where, accountID).Count(&n).Error; err != nil {
			return false, fmt.Errorf("account erasure: count %s naming %q: %w", check.table, accountID, err)
		}
		if n > 0 {
			return true, nil
		}
	}
	var n int64
	if err := db.Table("events").Where("aggregate_id = ?", accountID).Count(&n).Error; err != nil {
		return false, fmt.Errorf("account erasure: count events of %q: %w", accountID, err)
	}
	if n > 0 {
		return true, nil
	}
	// An event naming the account in its payload is left over unless its
	// aggregate moved out of the account: that stream is another account's
	// now, and the purge leaves it (wm-myzy4t).
	var named []string
	if err := db.Table("events").Where(payloadAccountClause(db), accountID).
		Distinct().Pluck("aggregate_id", &named).Error; err != nil {
		return false, fmt.Errorf("account erasure: list events naming %q: %w", accountID, err)
	}
	if len(named) == 0 {
		return false, nil
	}
	movedOut, err := movedOutOf(db, accountID)
	if err != nil {
		return false, err
	}
	for _, id := range named {
		if !movedOut[id] {
			return true, nil
		}
	}
	return false, nil
}

// movedOutOf returns the aggregates whose history moved them out of the
// account and not back: every aggregate with a Resource.AccountAdopted from
// the account whose latest Resource.AccountAdopted names another account as
// the owner. A move is only ever recorded on a resource in its source
// account, and nothing after a move empties the owner, so the latest move's
// target is the resource's owner.
func movedOutOf(db *gorm.DB, accountID string) (map[string]bool, error) {
	var rows []struct {
		AggregateID string
		SequenceNo  int
		Owner       string
	}
	err := db.Table("events").
		Select("aggregate_id, sequence_no, "+payloadField(db, "AccountID")+" AS owner").
		Where("event_type = ? AND aggregate_id IN (?)", adoptedEventType,
			db.Table("events").Select("aggregate_id").
				Where("event_type = ? AND "+payloadField(db, "FromAccountID")+" = ?", adoptedEventType, accountID)).
		Order("aggregate_id, sequence_no").
		Scan(&rows).Error
	if err != nil {
		return nil, fmt.Errorf("account erasure: list resources moved out of %q: %w", accountID, err)
	}
	latest := map[string]string{}
	for _, row := range rows {
		latest[row.AggregateID] = row.Owner // ordered by sequence: the last one wins
	}
	movedOut := map[string]bool{}
	for id, owner := range latest {
		if owner != accountID {
			movedOut[id] = true
		}
	}
	return movedOut, nil
}

// adoptedEventType is entities.ResourceAccountAdopted's stored type name.
var adoptedEventType = entities.ResourceAccountAdopted{}.EventType()

// ownResourceURNs lists the account's resources that are still its own:
// every record naming the account except one whose history moved it out
// (movedOut, from movedOutOf). Such a record has not caught up with the move
// (a reproject is due); the rows the purge deletes by account are read model
// a reproject rebuilds in the new account, but what is keyed by the URN — its
// events, its triples, its graph data — belongs to the account it moved to.
// Enumerate and the purge both read this list, so the graph drop and the row
// purge agree on what is the account's (Copilot 4580547756).
func ownResourceURNs(db *gorm.DB, accountID string, movedOut map[string]bool) ([]string, error) {
	urns, err := resourceURNsOf(db, accountID)
	if err != nil {
		return nil, err
	}
	own := urns[:0]
	for _, urn := range urns {
		if !movedOut[urn] {
			own = append(own, urn)
		}
	}
	return own, nil
}

func resourceURNsOf(db *gorm.DB, accountID string) ([]string, error) {
	var urns []string
	// Unscoped: a soft-deleted resource is still the account's, and its
	// triples and references are still keyed by its URN.
	if err := db.Unscoped().Model(&models.Resource{}).Where("account_id = ?", accountID).
		Pluck("id", &urns).Error; err != nil {
		return nil, fmt.Errorf("account erasure: list resources of %q: %w", accountID, err)
	}
	return urns, nil
}

// payloadAccountClause is the WHERE clause that reads AccountID out of an
// event payload, per dialect: PostgreSQL stores the payload as jsonb and
// SQLite as JSON text.
func payloadAccountClause(db *gorm.DB) string {
	return payloadField(db, "AccountID") + " = ?"
}

// payloadField is the SQL expression that reads one top-level field out of
// an event payload as text, per dialect. field is always a constant here.
func payloadField(db *gorm.DB, field string) string {
	return payloadFieldOf(db, "", field)
}

// payloadFieldOf is payloadField on the payload column of table, a table
// name or alias ("" for an unqualified column). table and field are always
// constants here.
func payloadFieldOf(db *gorm.DB, table, field string) string {
	col := "payload"
	if table != "" {
		col = table + ".payload"
	}
	if db.Name() == "postgres" {
		return col + " ->> '" + field + "'"
	}
	return "json_extract(" + col + ", '$." + field + "')"
}

// pluckByChunk reads column from table for every row whose keyColumn is in
// keys, keys bound purgeChunk at a time.
func pluckByChunk(tx *gorm.DB, table, column, keyColumn string, keys []string) ([]string, error) {
	var out []string
	err := forEachChunk(keys, func(chunk []string) error {
		var found []string
		if err := tx.Table(table).Where(keyColumn+" IN ?", chunk).Pluck(column, &found).Error; err != nil {
			return err
		}
		out = append(out, found...)
		return nil
	})
	return out, err
}

// forEachChunk calls fn with successive slices of at most purgeChunk ids, and
// not at all for an empty list.
func forEachChunk(ids []string, fn func(chunk []string) error) error {
	for start := 0; start < len(ids); start += purgeChunk {
		end := min(start+purgeChunk, len(ids))
		if err := fn(ids[start:end]); err != nil {
			return err
		}
	}
	return nil
}
