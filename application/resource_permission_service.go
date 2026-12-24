package application

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"

	"github.com/wepala/weos/v3/domain/entities"
	"github.com/wepala/weos/v3/domain/repositories"
	"github.com/wepala/weos/v3/internal/config"

	"github.com/akeemphilbert/pericarp/pkg/auth"
	authrepos "github.com/akeemphilbert/pericarp/pkg/auth/domain/repositories"
	"go.uber.org/fx"
)

type GrantPermissionCommand struct {
	ResourceID string          `json:"resource_id"`
	AgentID    string          `json:"agent_id"`
	Actions    json.RawMessage `json:"actions"` // JSON array: ["read","modify","delete"]
}

type RevokePermissionCommand struct {
	ResourceID string `json:"resource_id"`
	AgentID    string `json:"agent_id"`
}

type ResourcePermissionService interface {
	Grant(ctx context.Context, cmd GrantPermissionCommand) error
	Revoke(ctx context.Context, cmd RevokePermissionCommand) error
	ListForResource(ctx context.Context, resourceID string) ([]*entities.ResourcePermission, error)
}

type resourcePermissionService struct {
	permRepo     repositories.ResourcePermissionRepository
	resourceRepo repositories.ResourceRepository
	accountRepo  authrepos.AccountRepository
	// fence is nil in a test that builds the service by hand, and reads as off.
	fence  *AccountFence
	logger entities.Logger
}

func ProvideResourcePermissionService(params struct {
	fx.In
	PermRepo     repositories.ResourcePermissionRepository
	ResourceRepo repositories.ResourceRepository
	AccountRepo  authrepos.AccountRepository
	Fence        *AccountFence `optional:"true"`
	Logger       entities.Logger
}) ResourcePermissionService {
	return &resourcePermissionService{
		permRepo:     params.PermRepo,
		resourceRepo: params.ResourceRepo,
		accountRepo:  params.AccountRepo,
		fence:        params.Fence,
		logger:       params.Logger,
	}
}

// granteeInAccount refuses a grant that the armed account fence would make
// worthless (wm-mki1xt): a read never crosses the fence, so a grant to a
// person who is not a member of the record's account gives them nothing. A
// record of the instance's own account has no members, and its records are
// not reached through grants once the fence is on, so a grant on one is
// refused too.
//
// Off mode, and a fence not yet armed, keep the behavior from before: reads
// there still follow the rules that consult grants across accounts. An
// account adoption, which grants its agent read on a record still in the
// member-less source account, does not come through here: it takes
// grantReadForAdoption.
func (s *resourcePermissionService) granteeInAccount(
	ctx context.Context, resource *entities.Resource, grantee string,
) error {
	if !s.fence.Armed() {
		return nil
	}
	account := resource.AccountID()
	if account != "" && account != InstanceAccountID {
		role, err := s.accountRepo.FindMemberRole(ctx, account, grantee)
		if err != nil {
			return fmt.Errorf("read the membership of %s in account %s: %w", grantee, account, err)
		}
		if role != "" {
			return nil
		}
	}
	return fmt.Errorf("%w: %s is not a member of account %s, which holds resource %s",
		entities.ErrGranteeOutsideAccount, grantee, account, resource.GetID())
}

// canManagePermissions decides who grants, revokes and lists the permissions
// on resource: the system; for a record the instance owns (outside
// ACCOUNT_MODE=off), the instance's owner or admin, as for a change to it
// (checkInstanceAdmin); an owner or admin of the RECORD's account, as
// checkMemberAccess decides it; and the record's creator.
//
// The role is read in the record's account, never in the caller's own: every
// person owns their personal account, so a role read there let anyone who knew
// a record's id grant themselves read on it (wm-9hth6j). A notification is its
// recipient's alone, so an owner or admin of its account does not manage it;
// nor do they manage a member-private record of somebody else's, or they could
// grant themselves the read the fence refuses them (AccountFence.closedToRoles).
// They are given the read's own answer: whoever cannot read such a record is
// told it is not found, and whoever reads it by a grant is refused as a caller
// who may not manage it.
// The creator is checked before the role, so a membership read that fails
// refuses only a caller who is not the creator.
// A record with no account has no account to hold a role in: its creator
// manages it. One with no creator either is managed by the system only; a
// grant on it gives nothing, because a record with no account exists only
// while the fence is unarmed, where every caller already has every action on
// a record with no creator.
func (s *resourcePermissionService) canManagePermissions(
	ctx context.Context, resource *entities.Resource,
) error {
	identity := auth.AgentFromCtx(ctx)
	if identity == nil {
		return nil // system context
	}
	account := resource.AccountID()
	if account == InstanceAccountID && s.fence.Mode() != config.AccountModeOff {
		return checkInstanceAdmin(ctx, s.fence, s.accountRepo, identity, s.logger)
	}
	// The creator first: it needs no query, and a membership read that fails
	// does not refuse the person who made the record.
	if resource.CreatedBy() != "" && resource.CreatedBy() == identity.AgentID {
		return nil
	}
	if s.fence.closedToRoles(resource) {
		// The read's own answer (checkInstanceAccess). To a caller the read
		// tells "not found", a 403 would confirm the record is there; to a
		// holder of a read grant, "not found" would deny a record they have
		// open (wm-euk4hs).
		reads, err := s.permRepo.HasPermission(ctx, resource.GetID(), identity.AgentID, "read")
		if err != nil {
			return accessUnchecked(ctx, s.logger, "grant", err, "agentID", identity.AgentID, "resource", resource.GetID())
		}
		if reads {
			return entities.ErrAccessDenied
		}
		return fmt.Errorf("resource %q: %w", resource.GetID(), repositories.ErrNotFound)
	}
	if account != "" && resource.TypeSlug() != NotificationTypeSlug && s.accountRepo != nil {
		role, err := s.accountRepo.FindMemberRole(ctx, account, identity.AgentID)
		if err != nil {
			// A membership that cannot be read refuses: it is a fault to
			// surface (a 500 at the route), never a role to guess.
			return accessUnchecked(ctx, s.logger, "role", err,
				"agentID", identity.AgentID, "account", account, "resource", resource.GetID())
		}
		if role == "admin" || role == "owner" {
			return nil
		}
	}
	return entities.ErrAccessDenied
}

func (s *resourcePermissionService) Grant(
	ctx context.Context, cmd GrantPermissionCommand,
) error {
	resource, err := s.resourceRepo.FindByID(ctx, cmd.ResourceID)
	if err != nil {
		return fmt.Errorf("resource not found: %w", err)
	}
	if err := s.canManagePermissions(ctx, resource); err != nil {
		return err
	}
	if err := s.granteeInAccount(ctx, resource, cmd.AgentID); err != nil {
		return err
	}

	var actions []string
	if err := json.Unmarshal(cmd.Actions, &actions); err != nil {
		return fmt.Errorf("invalid actions: %w", err)
	}

	identity := auth.AgentFromCtx(ctx)
	grantedBy := ""
	if identity != nil {
		grantedBy = identity.AgentID
	}

	perm := &entities.ResourcePermission{
		ResourceID: cmd.ResourceID,
		AgentID:    cmd.AgentID,
		Actions:    actions,
		GrantedBy:  grantedBy,
	}
	if err := s.permRepo.Grant(ctx, perm); err != nil {
		return fmt.Errorf("failed to grant permission: %w", err)
	}

	s.logger.Info(ctx, "permission granted",
		"resource", cmd.ResourceID, "agent", cmd.AgentID, "actions", actions)
	return nil
}

func (s *resourcePermissionService) Revoke(
	ctx context.Context, cmd RevokePermissionCommand,
) error {
	resource, err := s.resourceRepo.FindByID(ctx, cmd.ResourceID)
	if err != nil {
		return fmt.Errorf("resource not found: %w", err)
	}
	if err := s.canManagePermissions(ctx, resource); err != nil {
		return err
	}

	if err := s.permRepo.Revoke(ctx, cmd.ResourceID, cmd.AgentID); err != nil {
		return fmt.Errorf("failed to revoke permission: %w", err)
	}

	s.logger.Info(ctx, "permission revoked",
		"resource", cmd.ResourceID, "agent", cmd.AgentID)
	return nil
}

func (s *resourcePermissionService) ListForResource(
	ctx context.Context, resourceID string,
) ([]*entities.ResourcePermission, error) {
	resource, err := s.resourceRepo.FindByID(ctx, resourceID)
	if err != nil {
		return nil, fmt.Errorf("resource not found: %w", err)
	}
	if err := s.canManagePermissions(ctx, resource); err != nil {
		return nil, err
	}
	return s.permRepo.FindByResource(ctx, resourceID)
}

// adoptionGranter is the grant an account adoption gives its agent on each
// resource it moves (AccountAdoptionService.grantRead). It is unexported, and
// only an adoption calls it, so the public Grant keeps every check it has.
type adoptionGranter interface {
	grantReadForAdoption(ctx context.Context, id, agent, from, to string) (bool, error)
}

var _ adoptionGranter = (*resourcePermissionService)(nil)

// grantReadForAdoption gives agent read on the resource id, which an account
// adoption is moving from the member-less account from into to, and reports
// whether it wrote a grant. A grant agent already holds with read is left as
// it is; one without read keeps its actions and gains read.
//
// The public Grant cannot do this once the account fence is armed (Copilot
// review 6317066829): it reads the record as the agent, in to, and the fence
// answers not found for a record still in from; and its membership check
// refuses a grantee outside the record's account, which from (no members) always
// is. So this reads the record with ctx as the run gives it (the system's),
// and checks what the run's own preconditions say instead: the record is in
// from or in to, and agent is an owner or an admin of to — the account the
// record is moving into, where the grant takes effect.
func (s *resourcePermissionService) grantReadForAdoption(
	ctx context.Context, id, agent, from, to string,
) (bool, error) {
	resource, err := s.resourceRepo.FindByID(ctx, id)
	if err != nil {
		return false, fmt.Errorf("resource not found: %w", err)
	}
	if account := resource.AccountID(); account != from && account != to {
		return false, fmt.Errorf("%w: resource %s is in account %s, not in %s or %s",
			entities.ErrAccessDenied, id, account, from, to)
	}
	role, err := s.accountRepo.FindMemberRole(ctx, to, agent)
	if err != nil {
		return false, fmt.Errorf("read the membership of %s in account %s: %w", agent, to, err)
	}
	if role != "owner" && role != "admin" {
		return false, fmt.Errorf("%w: %s is not an owner or an admin of account %s",
			entities.ErrAccessDenied, agent, to)
	}
	held, err := s.permRepo.FindByResource(ctx, id)
	if err != nil {
		return false, fmt.Errorf("read the grants on the resource: %w", err)
	}
	actions := []string{"read"}
	for _, p := range held {
		if p.AgentID != agent {
			continue
		}
		if slices.Contains(p.Actions, "read") {
			return false, nil
		}
		actions = append(slices.Clone(p.Actions), "read")
	}
	if err := s.permRepo.Grant(ctx, &entities.ResourcePermission{
		ResourceID: id, AgentID: agent, Actions: actions, GrantedBy: agent,
	}); err != nil {
		return false, fmt.Errorf("grant %s read on the resource: %w", agent, err)
	}
	s.logger.Info(ctx, "permission granted by an account adoption",
		"resource", id, "agent", agent, "actions", actions, "from", from, "to", to)
	return true, nil
}
