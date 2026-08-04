package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/bjo4/multiplayer-agents/internal/auth"
	"github.com/bjo4/multiplayer-agents/internal/domain"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type Postgres struct {
	pool *pgxpool.Pool
}

func NewPostgres(ctx context.Context, url string) (*Postgres, error) {
	pool, err := pgxpool.New(ctx, url)
	if err != nil {
		return nil, fmt.Errorf("open postgres: %w", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("ping postgres: %w", err)
	}
	return &Postgres{pool: pool}, nil
}

func (p *Postgres) Close() error {
	p.pool.Close()
	return nil
}

func (p *Postgres) Health(ctx context.Context) error { return p.pool.Ping(ctx) }

func mapPGError(err error) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil && (strings.Contains(err.Error(), "duplicate key") || strings.Contains(err.Error(), "unique constraint")) {
		return ErrConflict
	}
	return err
}

func (p *Postgres) Bootstrap(ctx context.Context, user domain.User, passwordHash string) error {
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	var count int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM users`).Scan(&count); err != nil {
		return err
	}
	if count != 0 {
		return ErrAlreadyBootstrapped
	}
	_, err = tx.Exec(ctx, `
		INSERT INTO users (id, email, name, password_hash, installation_admin, created_at)
		VALUES ($1, lower($2), $3, $4, true, $5)`,
		user.ID, user.Email, user.Name, passwordHash, user.CreatedAt)
	if err != nil {
		return mapPGError(err)
	}
	return tx.Commit(ctx)
}

func (p *Postgres) Authenticate(ctx context.Context, email, password string) (domain.User, error) {
	var user domain.User
	var hash string
	err := p.pool.QueryRow(ctx, `
		SELECT id, email, name, installation_admin, created_at, password_hash
		FROM users WHERE email = lower($1)`, email).
		Scan(&user.ID, &user.Email, &user.Name, &user.InstallationAdmin, &user.CreatedAt, &hash)
	// An empty hash marks a federated-only account; VerifyPassword rejects it,
	// but saying so here keeps the intent from depending on that detail.
	if err != nil || hash == "" || !auth.VerifyPassword(hash, password) {
		return domain.User{}, ErrForbidden
	}
	return user, nil
}

func (p *Postgres) UserByFederatedIdentity(ctx context.Context, issuer, subject string) (domain.User, error) {
	var user domain.User
	err := p.pool.QueryRow(ctx, `
		UPDATE user_identities SET last_login_at = now()
		WHERE issuer = $1 AND subject = $2
		RETURNING (SELECT id FROM users WHERE users.id = user_identities.user_id)`,
		issuer, subject).Scan(&user.ID)
	if err != nil {
		return domain.User{}, mapPGError(err)
	}
	err = p.pool.QueryRow(ctx, `
		SELECT id, email, name, installation_admin, created_at FROM users WHERE id = $1`, user.ID).
		Scan(&user.ID, &user.Email, &user.Name, &user.InstallationAdmin, &user.CreatedAt)
	return user, mapPGError(err)
}

func (p *Postgres) UserByEmail(ctx context.Context, email string) (domain.User, error) {
	var user domain.User
	err := p.pool.QueryRow(ctx, `
		SELECT id, email, name, installation_admin, created_at
		FROM users WHERE email = lower($1)`, email).
		Scan(&user.ID, &user.Email, &user.Name, &user.InstallationAdmin, &user.CreatedAt)
	return user, mapPGError(err)
}

func (p *Postgres) LinkFederatedIdentity(ctx context.Context, issuer, subject, userID string) error {
	_, err := p.pool.Exec(ctx, `
		INSERT INTO user_identities(issuer, subject, user_id, last_login_at)
		VALUES($1, $2, $3, now())`, issuer, subject, userID)
	return mapPGError(err)
}

func (p *Postgres) CreateFederatedUser(ctx context.Context, user domain.User, issuer, subject string) error {
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	// An empty password hash never verifies, so the account is reachable only
	// through the identity provider.
	if _, err := tx.Exec(ctx, `
		INSERT INTO users(id, email, name, password_hash, installation_admin, created_at)
		VALUES($1, lower($2), $3, '', false, $4)`,
		user.ID, user.Email, user.Name, user.CreatedAt); err != nil {
		return mapPGError(err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO user_identities(issuer, subject, user_id, last_login_at)
		VALUES($1, $2, $3, now())`, issuer, subject, user.ID); err != nil {
		return mapPGError(err)
	}
	return tx.Commit(ctx)
}

func (p *Postgres) CreateAuthSession(ctx context.Context, session domain.AuthSession) error {
	_, err := p.pool.Exec(ctx, `
		INSERT INTO auth_sessions (id, user_id, expires_at) VALUES ($1, $2, $3)`,
		session.ID, session.UserID, session.ExpiresAt)
	return mapPGError(err)
}

func (p *Postgres) UserByAuthSession(ctx context.Context, id string) (domain.User, error) {
	var user domain.User
	err := p.pool.QueryRow(ctx, `
		SELECT u.id, u.email, u.name, u.installation_admin, u.created_at
		FROM auth_sessions s
		JOIN users u ON u.id = s.user_id
		WHERE s.id = $1 AND s.expires_at > now()`, id).
		Scan(&user.ID, &user.Email, &user.Name, &user.InstallationAdmin, &user.CreatedAt)
	return user, mapPGError(err)
}

func (p *Postgres) DeleteAuthSession(ctx context.Context, id string) error {
	_, err := p.pool.Exec(ctx, `DELETE FROM auth_sessions WHERE id = $1`, id)
	return err
}

func (p *Postgres) CreateOrganization(ctx context.Context, org domain.Organization, member domain.Membership) error {
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if _, err = tx.Exec(ctx, `
		INSERT INTO organizations (id, name, slug, created_at) VALUES ($1, $2, $3, $4)`,
		org.ID, org.Name, org.Slug, org.CreatedAt); err != nil {
		return mapPGError(err)
	}
	if _, err = tx.Exec(ctx, `
		INSERT INTO memberships (organization_id, user_id, role) VALUES ($1, $2, $3)`,
		member.OrganizationID, member.UserID, member.Role); err != nil {
		return mapPGError(err)
	}
	return tx.Commit(ctx)
}

func (p *Postgres) ListOrganizations(ctx context.Context, userID string) ([]domain.Organization, error) {
	rows, err := p.pool.Query(ctx, `
		SELECT o.id, o.name, o.slug, m.role, o.created_at
		FROM organizations o JOIN memberships m ON m.organization_id = o.id
		WHERE m.user_id = $1 ORDER BY o.created_at`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []domain.Organization
	for rows.Next() {
		var item domain.Organization
		if err := rows.Scan(&item.ID, &item.Name, &item.Slug, &item.Role, &item.CreatedAt); err != nil {
			return nil, err
		}
		result = append(result, item)
	}
	return result, rows.Err()
}

func (p *Postgres) OrganizationRole(ctx context.Context, organizationID, userID string) (domain.Role, error) {
	var role domain.Role
	err := p.pool.QueryRow(ctx, `
		SELECT role FROM memberships WHERE organization_id = $1 AND user_id = $2`,
		organizationID, userID).Scan(&role)
	return role, mapPGError(err)
}

func (p *Postgres) ListOrganizationMembers(ctx context.Context, organizationID string) ([]domain.OrganizationMember, error) {
	rows, err := p.pool.Query(ctx, `
		SELECT u.id,u.email,u.name,m.role,u.created_at
		FROM memberships m
		JOIN users u ON u.id=m.user_id
		WHERE m.organization_id=$1
		ORDER BY CASE m.role
			WHEN 'owner' THEN 1 WHEN 'admin' THEN 2 WHEN 'member' THEN 3 ELSE 4 END,
			u.name,u.email`, organizationID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []domain.OrganizationMember
	for rows.Next() {
		var item domain.OrganizationMember
		if err := rows.Scan(&item.UserID, &item.Email, &item.Name, &item.Role, &item.CreatedAt); err != nil {
			return nil, err
		}
		result = append(result, item)
	}
	return result, rows.Err()
}

func (p *Postgres) CreateInvitation(ctx context.Context, invitation domain.Invitation, tokenHash string) error {
	_, err := p.pool.Exec(ctx, `
		INSERT INTO invitations(id,organization_id,email,role,token_hash,expires_at,created_by)
		VALUES($1,$2,lower($3),$4,$5,$6,$7)`,
		invitation.ID, invitation.OrganizationID, invitation.Email, invitation.Role,
		tokenHash, invitation.ExpiresAt, invitation.CreatedBy)
	return mapPGError(err)
}

func (p *Postgres) AcceptInvitation(ctx context.Context, token string, user domain.User, passwordHash string) (domain.Organization, error) {
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return domain.Organization{}, err
	}
	defer tx.Rollback(ctx)
	var invitation domain.Invitation
	err = tx.QueryRow(ctx, `
		SELECT id,organization_id,email,role,expires_at,accepted_at,created_by
		FROM invitations
		WHERE token_hash=$1 AND accepted_at IS NULL AND expires_at > now()
		FOR UPDATE`, auth.TokenHash(token)).
		Scan(&invitation.ID, &invitation.OrganizationID, &invitation.Email, &invitation.Role,
			&invitation.ExpiresAt, &invitation.AcceptedAt, &invitation.CreatedBy)
	if err != nil {
		return domain.Organization{}, mapPGError(err)
	}
	if !strings.EqualFold(invitation.Email, user.Email) {
		return domain.Organization{}, ErrForbidden
	}
	_, err = tx.Exec(ctx, `
		INSERT INTO users(id,email,name,password_hash,installation_admin,created_at)
		VALUES($1,lower($2),$3,$4,false,$5)`,
		user.ID, user.Email, user.Name, passwordHash, user.CreatedAt)
	if err != nil {
		return domain.Organization{}, mapPGError(err)
	}
	if _, err = tx.Exec(ctx, `
		INSERT INTO memberships(organization_id,user_id,role) VALUES($1,$2,$3)`,
		invitation.OrganizationID, user.ID, invitation.Role); err != nil {
		return domain.Organization{}, mapPGError(err)
	}
	if _, err = tx.Exec(ctx, `UPDATE invitations SET accepted_at=now() WHERE id=$1`, invitation.ID); err != nil {
		return domain.Organization{}, err
	}
	var org domain.Organization
	if err = tx.QueryRow(ctx, `
		SELECT id,name,slug,created_at FROM organizations WHERE id=$1`, invitation.OrganizationID).
		Scan(&org.ID, &org.Name, &org.Slug, &org.CreatedAt); err != nil {
		return domain.Organization{}, err
	}
	org.Role = invitation.Role
	return org, tx.Commit(ctx)
}

func (p *Postgres) CreateWorkspace(ctx context.Context, workspace domain.Workspace) error {
	_, err := p.pool.Exec(ctx, `
		INSERT INTO workspaces (id, organization_id, name, slug, created_at)
		VALUES ($1, $2, $3, $4, $5)`,
		workspace.ID, workspace.OrganizationID, workspace.Name, workspace.Slug, workspace.CreatedAt)
	return mapPGError(err)
}

func (p *Postgres) ListWorkspaces(ctx context.Context, organizationID string) ([]domain.Workspace, error) {
	rows, err := p.pool.Query(ctx, `
		SELECT id, organization_id, name, slug, created_at
		FROM workspaces WHERE organization_id = $1 ORDER BY created_at`, organizationID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []domain.Workspace
	for rows.Next() {
		var item domain.Workspace
		if err := rows.Scan(&item.ID, &item.OrganizationID, &item.Name, &item.Slug, &item.CreatedAt); err != nil {
			return nil, err
		}
		result = append(result, item)
	}
	return result, rows.Err()
}

func (p *Postgres) SubmitMCPToolCall(ctx context.Context, call domain.MCPToolCall) error {
	_, err := p.pool.Exec(ctx, `
		INSERT INTO mcp_tool_calls(id,organization_id,session_id,worker_id,request,state)
		VALUES($1,$2,$3,$4,$5,'pending')`,
		call.ID, call.OrganizationID, call.SessionID, call.WorkerID, call.Request)
	return mapPGError(err)
}

// ClaimMCPToolCall hands the oldest pending call for this worker to exactly one
// caller. SKIP LOCKED is what makes that safe when several Control Plane
// instances serve claims concurrently.
func (p *Postgres) ClaimMCPToolCall(ctx context.Context, workerID string) (domain.MCPToolCall, error) {
	var call domain.MCPToolCall
	err := p.pool.QueryRow(ctx, `
		UPDATE mcp_tool_calls SET state='claimed', updated_at=now()
		WHERE id = (
			SELECT id FROM mcp_tool_calls
			WHERE worker_id=$1 AND state='pending'
			ORDER BY created_at
			FOR UPDATE SKIP LOCKED
			LIMIT 1
		)
		RETURNING id,organization_id,session_id,worker_id,request,state,created_at`, workerID).
		Scan(&call.ID, &call.OrganizationID, &call.SessionID, &call.WorkerID,
			&call.Request, &call.State, &call.CreatedAt)
	return call, mapPGError(err)
}

// CompleteMCPToolCall records an answer. A call the caller already abandoned
// stays abandoned, so a late result cannot resurrect it.
func (p *Postgres) CompleteMCPToolCall(ctx context.Context, id string, response []byte, callErr string) error {
	tag, err := p.pool.Exec(ctx, `
		UPDATE mcp_tool_calls SET state='done', response=$2, error=$3, updated_at=now()
		WHERE id=$1 AND state IN ('pending','claimed')`, id, response, callErr)
	if err != nil {
		return mapPGError(err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// AbandonMCPToolCall marks a call whose caller gave up. A worker that has not
// claimed it yet will never run it, so an approved tool cannot fire long after
// the Agent stopped waiting for it.
func (p *Postgres) AbandonMCPToolCall(ctx context.Context, id string) error {
	_, err := p.pool.Exec(ctx, `
		UPDATE mcp_tool_calls SET state='abandoned', updated_at=now()
		WHERE id=$1 AND state='pending'`, id)
	return mapPGError(err)
}

func (p *Postgres) MCPToolCall(ctx context.Context, id string) (domain.MCPToolCall, error) {
	var call domain.MCPToolCall
	err := p.pool.QueryRow(ctx, `
		SELECT id,organization_id,session_id,worker_id,request,state,
		       coalesce(response,''::bytea),error,created_at
		FROM mcp_tool_calls WHERE id=$1`, id).
		Scan(&call.ID, &call.OrganizationID, &call.SessionID, &call.WorkerID,
			&call.Request, &call.State, &call.Response, &call.Error, &call.CreatedAt)
	return call, mapPGError(err)
}

// DeleteMCPToolCall removes a delivered call so its ciphertext does not linger.
func (p *Postgres) DeleteMCPToolCall(ctx context.Context, id string) error {
	_, err := p.pool.Exec(ctx, `DELETE FROM mcp_tool_calls WHERE id=$1`, id)
	return err
}

// PurgeStaleMCPToolCalls clears rows whose Control Plane instance died before
// it could delete them.
func (p *Postgres) PurgeStaleMCPToolCalls(ctx context.Context, olderThan time.Duration) error {
	_, err := p.pool.Exec(ctx,
		`DELETE FROM mcp_tool_calls WHERE created_at < now() - $1::interval`,
		olderThan.String())
	return err
}

func (p *Postgres) CreateSecret(ctx context.Context, item domain.Secret) error {
	_, err := p.pool.Exec(ctx, `
		INSERT INTO secrets(id,organization_id,name,description,ciphertext,created_by,created_at,updated_at)
		VALUES($1,$2,$3,$4,$5,$6,$7,$8)`,
		item.ID, item.OrganizationID, item.Name, item.Description, item.Ciphertext,
		item.CreatedBy, item.CreatedAt, item.UpdatedAt)
	return mapPGError(err)
}

func (p *Postgres) ListSecrets(ctx context.Context, organizationID string) ([]domain.Secret, error) {
	rows, err := p.pool.Query(ctx, `
		SELECT id,organization_id,name,description,created_by,created_at,updated_at
		FROM secrets WHERE organization_id=$1 ORDER BY created_at`, organizationID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []domain.Secret
	for rows.Next() {
		var item domain.Secret
		if err := rows.Scan(&item.ID, &item.OrganizationID, &item.Name, &item.Description,
			&item.CreatedBy, &item.CreatedAt, &item.UpdatedAt); err != nil {
			return nil, err
		}
		result = append(result, item)
	}
	return result, rows.Err()
}

func (p *Postgres) Secret(ctx context.Context, id string) (domain.Secret, error) {
	var item domain.Secret
	err := p.pool.QueryRow(ctx, `
		SELECT id,organization_id,name,description,ciphertext,created_by,created_at,updated_at
		FROM secrets WHERE id=$1`, id).
		Scan(&item.ID, &item.OrganizationID, &item.Name, &item.Description, &item.Ciphertext,
			&item.CreatedBy, &item.CreatedAt, &item.UpdatedAt)
	return item, mapPGError(err)
}

func (p *Postgres) CreateModelProvider(ctx context.Context, item domain.ModelProvider) error {
	_, err := p.pool.Exec(ctx, `
		INSERT INTO model_providers(id,organization_id,name,base_url,secret_id,created_by,created_at,updated_at)
		VALUES($1,$2,$3,$4,$5,$6,$7,$8)`,
		item.ID, item.OrganizationID, item.Name, item.BaseURL, item.SecretID,
		item.CreatedBy, item.CreatedAt, item.UpdatedAt)
	return mapPGError(err)
}

func (p *Postgres) ListModelProviders(ctx context.Context, organizationID string) ([]domain.ModelProvider, error) {
	rows, err := p.pool.Query(ctx, `
		SELECT id,organization_id,name,base_url,secret_id,created_by,created_at,updated_at
		FROM model_providers WHERE organization_id=$1 ORDER BY created_at`, organizationID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []domain.ModelProvider
	for rows.Next() {
		var item domain.ModelProvider
		if err := rows.Scan(&item.ID, &item.OrganizationID, &item.Name, &item.BaseURL,
			&item.SecretID, &item.CreatedBy, &item.CreatedAt, &item.UpdatedAt); err != nil {
			return nil, err
		}
		result = append(result, item)
	}
	return result, rows.Err()
}

func (p *Postgres) ModelProvider(ctx context.Context, id string) (domain.ModelProvider, error) {
	var item domain.ModelProvider
	err := p.pool.QueryRow(ctx, `
		SELECT id,organization_id,name,base_url,secret_id,created_by,created_at,updated_at
		FROM model_providers WHERE id=$1`, id).
		Scan(&item.ID, &item.OrganizationID, &item.Name, &item.BaseURL,
			&item.SecretID, &item.CreatedBy, &item.CreatedAt, &item.UpdatedAt)
	return item, mapPGError(err)
}

func (p *Postgres) CreateMCPServer(ctx context.Context, item domain.MCPServer) error {
	_, err := p.pool.Exec(ctx, `
		INSERT INTO mcp_servers(id,organization_id,name,transport,endpoint,command,environment,secret_id,image,created_by,created_at)
		VALUES($1,$2,$3,$4,$5,$6,$7,nullif($8,'')::uuid,$9,$10,$11)`,
		item.ID, item.OrganizationID, item.Name, item.Transport, item.Endpoint,
		item.Command, item.Environment, item.SecretID, item.Image, item.CreatedBy, item.CreatedAt)
	return mapPGError(err)
}

func (p *Postgres) ListMCPServers(ctx context.Context, organizationID string) ([]domain.MCPServer, error) {
	rows, err := p.pool.Query(ctx, `
		SELECT id,organization_id,name,transport,endpoint,command,environment,
		       coalesce(secret_id::text,''),image,created_by,created_at
		FROM mcp_servers WHERE organization_id=$1 ORDER BY created_at`, organizationID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []domain.MCPServer
	for rows.Next() {
		var item domain.MCPServer
		if err := rows.Scan(&item.ID, &item.OrganizationID, &item.Name, &item.Transport,
			&item.Endpoint, &item.Command, &item.Environment, &item.SecretID,
			&item.Image, &item.CreatedBy, &item.CreatedAt); err != nil {
			return nil, err
		}
		result = append(result, item)
	}
	return result, rows.Err()
}

func (p *Postgres) MCPServer(ctx context.Context, id string) (domain.MCPServer, error) {
	var item domain.MCPServer
	err := p.pool.QueryRow(ctx, `
		SELECT id,organization_id,name,transport,endpoint,command,environment,
		       coalesce(secret_id::text,''),image,created_by,created_at
		FROM mcp_servers WHERE id=$1`, id).
		Scan(&item.ID, &item.OrganizationID, &item.Name, &item.Transport,
			&item.Endpoint, &item.Command, &item.Environment, &item.SecretID,
			&item.Image, &item.CreatedBy, &item.CreatedAt)
	return item, mapPGError(err)
}

func (p *Postgres) CreateSkill(ctx context.Context, item domain.Skill) error {
	_, err := p.pool.Exec(ctx, `
		INSERT INTO skills(id,organization_id,name,version,description,content,digest,created_by,created_at)
		VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9)`,
		item.ID, item.OrganizationID, item.Name, item.Version, item.Description,
		item.Content, item.Digest, item.CreatedBy, item.CreatedAt)
	return mapPGError(err)
}

func (p *Postgres) ListSkills(ctx context.Context, organizationID string) ([]domain.Skill, error) {
	rows, err := p.pool.Query(ctx, `
		SELECT id,organization_id,name,version,description,content,digest,created_by,created_at
		FROM skills WHERE organization_id=$1 ORDER BY name,version`, organizationID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []domain.Skill
	for rows.Next() {
		var item domain.Skill
		if err := rows.Scan(&item.ID, &item.OrganizationID, &item.Name, &item.Version,
			&item.Description, &item.Content, &item.Digest, &item.CreatedBy, &item.CreatedAt); err != nil {
			return nil, err
		}
		result = append(result, item)
	}
	return result, rows.Err()
}

func (p *Postgres) CreateAgentVersion(ctx context.Context, agent domain.AgentVersion) error {
	manifest, err := json.Marshal(agent.Manifest)
	if err != nil {
		return err
	}
	_, err = p.pool.Exec(ctx, `
		INSERT INTO agent_versions
		(id, organization_id, workspace_id, name, version, manifest, digest, created_by, created_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9)`,
		agent.ID, agent.OrganizationID, agent.WorkspaceID, agent.Name, agent.Version,
		manifest, agent.Digest, agent.CreatedBy, agent.CreatedAt)
	return mapPGError(err)
}

func scanAgent(row pgx.Row) (domain.AgentVersion, error) {
	var agent domain.AgentVersion
	var manifest []byte
	err := row.Scan(&agent.ID, &agent.OrganizationID, &agent.WorkspaceID, &agent.Name,
		&agent.Version, &manifest, &agent.Digest, &agent.CreatedBy, &agent.CreatedAt)
	if err != nil {
		return agent, mapPGError(err)
	}
	if err := json.Unmarshal(manifest, &agent.Manifest); err != nil {
		return agent, err
	}
	return agent, nil
}

func (p *Postgres) ListAgentVersions(ctx context.Context, organizationID, workspaceID string) ([]domain.AgentVersion, error) {
	rows, err := p.pool.Query(ctx, `
		SELECT id, organization_id, workspace_id, name, version, manifest, digest, created_by, created_at
		FROM agent_versions WHERE organization_id = $1 AND workspace_id = $2 ORDER BY created_at DESC`,
		organizationID, workspaceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []domain.AgentVersion
	for rows.Next() {
		agent, err := scanAgent(rows)
		if err != nil {
			return nil, err
		}
		result = append(result, agent)
	}
	return result, rows.Err()
}

func (p *Postgres) AgentVersion(ctx context.Context, id string) (domain.AgentVersion, error) {
	return scanAgent(p.pool.QueryRow(ctx, `
		SELECT id, organization_id, workspace_id, name, version, manifest, digest, created_by, created_at
		FROM agent_versions WHERE id = $1`, id))
}

func (p *Postgres) CreateSession(ctx context.Context, session domain.Session, event domain.Event) error {
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	_, err = tx.Exec(ctx, `
		INSERT INTO sessions
		(id, organization_id, workspace_id, agent_version_id, created_by, controller_user_id,
		 state, version, input, parent_session_id, checkpoint_id, created_at, updated_at,
		 trace_context)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,nullif($10,'')::uuid,nullif($11,'')::uuid,$12,$13,$14)`,
		session.ID, session.OrganizationID, session.WorkspaceID, session.AgentVersionID,
		session.CreatedBy, session.ControllerUserID, session.State, session.Version, session.Input,
		session.ParentSessionID, session.CheckpointID, session.CreatedAt, session.UpdatedAt,
		session.TraceContext)
	if err != nil {
		return mapPGError(err)
	}
	_, err = tx.Exec(ctx, `
		INSERT INTO session_events
		(id, organization_id, session_id, sequence, schema_version, type, occurred_at,
		 actor_type, actor_id, payload, trace_id, client_event_id)
		VALUES ($1,$2,$3,1,$4,$5,$6,$7,nullif($8,''),$9,nullif($10,''),nullif($11,''))`,
		event.ID, session.OrganizationID, session.ID, event.SchemaVersion, event.Type,
		event.OccurredAt, event.Actor.Type, event.Actor.ID, event.Payload, event.TraceID, event.ClientEventID)
	if err != nil {
		return mapPGError(err)
	}
	return tx.Commit(ctx)
}

func scanSession(row pgx.Row) (domain.Session, error) {
	var session domain.Session
	err := row.Scan(&session.ID, &session.OrganizationID, &session.WorkspaceID,
		&session.AgentVersionID, &session.CreatedBy, &session.ControllerUserID,
		&session.State, &session.Version, &session.Input, &session.ParentSessionID,
		&session.CheckpointID, &session.WorkerID, &session.RunnerID,
		&session.LeaseExpiresAt, &session.CreatedAt, &session.UpdatedAt,
		&session.TraceContext)
	return session, mapPGError(err)
}

const sessionColumns = `id, organization_id, workspace_id, agent_version_id, created_by,
	controller_user_id, state, version, input,
	coalesce(parent_session_id::text,''), coalesce(checkpoint_id::text,''),
	coalesce(worker_id,''), coalesce(runner_id,''), runtime_lease_expires_at,
	created_at, updated_at, trace_context`

func (p *Postgres) Session(ctx context.Context, id string) (domain.Session, error) {
	return scanSession(p.pool.QueryRow(ctx, `SELECT `+sessionColumns+` FROM sessions WHERE id = $1`, id))
}

func (p *Postgres) ListSessions(ctx context.Context, organizationID, workspaceID string, limit int) ([]domain.Session, error) {
	if limit <= 0 || limit > 200 {
		limit = 100
	}
	rows, err := p.pool.Query(ctx, `SELECT `+sessionColumns+`
		FROM sessions WHERE organization_id = $1 AND workspace_id = $2
		ORDER BY created_at DESC LIMIT $3`, organizationID, workspaceID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []domain.Session
	for rows.Next() {
		session, err := scanSession(rows)
		if err != nil {
			return nil, err
		}
		result = append(result, session)
	}
	return result, rows.Err()
}

func (p *Postgres) TransitionSession(ctx context.Context, id string, expectedVersion int64, state domain.SessionState, workerID string) (domain.Session, error) {
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return domain.Session{}, err
	}
	defer tx.Rollback(ctx)
	current, err := scanSession(tx.QueryRow(ctx, `SELECT `+sessionColumns+` FROM sessions WHERE id=$1 FOR UPDATE`, id))
	if err != nil {
		return domain.Session{}, err
	}
	if expectedVersion >= 0 && current.Version != expectedVersion {
		return domain.Session{}, ErrConflict
	}
	if err := domain.ValidateTransition(current.State, state); err != nil {
		return domain.Session{}, err
	}
	// Scanned through scanSession rather than a destination list written out
	// again here: the two drifted the moment a column was added, and the error
	// surfaced as a failed Session rather than as anything naming this query.
	current, err = scanSession(tx.QueryRow(ctx, `
		UPDATE sessions SET state=$2, version=version+1, updated_at=now(),
			worker_id=coalesce(nullif($3,''),worker_id)
		WHERE id=$1 RETURNING `+sessionColumns, id, state, workerID))
	if err != nil {
		return domain.Session{}, mapPGError(err)
	}
	return current, tx.Commit(ctx)
}

func (p *Postgres) HandoffSession(ctx context.Context, id string, expectedVersion int64, controllerID string) (domain.Session, error) {
	row := p.pool.QueryRow(ctx, `
		UPDATE sessions SET controller_user_id=$3, version=version+1, updated_at=now()
		WHERE id=$1 AND version=$2 RETURNING `+sessionColumns, id, expectedVersion, controllerID)
	session, err := scanSession(row)
	if errors.Is(err, ErrNotFound) {
		return domain.Session{}, ErrConflict
	}
	return session, err
}

func (p *Postgres) SetSessionModel(ctx context.Context, item domain.SessionModelSelection) error {
	_, err := p.pool.Exec(ctx, `
		INSERT INTO session_model_selections(session_id,binding_name,provider_id,model,updated_by,updated_at)
		VALUES($1,$2,$3,$4,$5,$6)
		ON CONFLICT(session_id,binding_name) DO UPDATE SET
			provider_id=excluded.provider_id, model=excluded.model,
			updated_by=excluded.updated_by, updated_at=excluded.updated_at`,
		item.SessionID, item.BindingName, item.ProviderID, item.Model, item.UpdatedBy, item.UpdatedAt)
	return mapPGError(err)
}

func scanSessionModel(row pgx.Row) (domain.SessionModelSelection, error) {
	var item domain.SessionModelSelection
	err := row.Scan(&item.SessionID, &item.BindingName, &item.ProviderID,
		&item.Model, &item.UpdatedBy, &item.UpdatedAt)
	return item, mapPGError(err)
}

func (p *Postgres) SessionModel(ctx context.Context, sessionID, bindingName string) (domain.SessionModelSelection, error) {
	return scanSessionModel(p.pool.QueryRow(ctx, `
		SELECT session_id,binding_name,provider_id,model,updated_by,updated_at
		FROM session_model_selections WHERE session_id=$1 AND binding_name=$2`,
		sessionID, bindingName))
}

func (p *Postgres) SessionModels(ctx context.Context, sessionID string) ([]domain.SessionModelSelection, error) {
	rows, err := p.pool.Query(ctx, `
		SELECT session_id,binding_name,provider_id,model,updated_by,updated_at
		FROM session_model_selections WHERE session_id=$1 ORDER BY binding_name`, sessionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []domain.SessionModelSelection
	for rows.Next() {
		item, err := scanSessionModel(rows)
		if err != nil {
			return nil, err
		}
		result = append(result, item)
	}
	return result, rows.Err()
}

func (p *Postgres) ClaimRuntimeJob(ctx context.Context, workerID, runnerID string, leaseUntil time.Time) (domain.RuntimeJob, error) {
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return domain.RuntimeJob{}, err
	}
	defer tx.Rollback(ctx)
	session, err := scanSession(tx.QueryRow(ctx, `SELECT `+sessionColumns+`
		FROM sessions WHERE state='queued' ORDER BY created_at FOR UPDATE SKIP LOCKED LIMIT 1`))
	if err != nil {
		return domain.RuntimeJob{}, err
	}
	session.State = domain.SessionProvisioning
	session.Version++
	session.WorkerID = workerID
	session.RunnerID = runnerID
	session.LeaseExpiresAt = &leaseUntil
	session.UpdatedAt = time.Now().UTC()
	if _, err := tx.Exec(ctx, `
		UPDATE sessions SET state=$2, version=$3, worker_id=$4, runner_id=$5,
			runtime_lease_expires_at=$6, updated_at=$7 WHERE id=$1`,
		session.ID, session.State, session.Version, workerID, runnerID,
		leaseUntil, session.UpdatedAt); err != nil {
		return domain.RuntimeJob{}, err
	}
	token, err := auth.RandomToken(32)
	if err != nil {
		return domain.RuntimeJob{}, err
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO agent_tokens (session_id, token_hash) VALUES ($1,$2)
		ON CONFLICT (session_id) DO UPDATE SET token_hash=excluded.token_hash, created_at=now()`,
		session.ID, auth.TokenHash(token)); err != nil {
		return domain.RuntimeJob{}, err
	}
	agent, err := scanAgent(tx.QueryRow(ctx, `
		SELECT id, organization_id, workspace_id, name, version, manifest, digest, created_by, created_at
		FROM agent_versions WHERE id=$1`, session.AgentVersionID))
	if err != nil {
		return domain.RuntimeJob{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return domain.RuntimeJob{}, err
	}
	return domain.RuntimeJob{Session: session, Agent: agent, AgentToken: token,
		TraceContext: session.TraceContext}, nil
}

func (p *Postgres) RecoverRuntimeJob(ctx context.Context, workerID, runnerID string, leaseUntil time.Time) (domain.RuntimeJob, error) {
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return domain.RuntimeJob{}, err
	}
	defer tx.Rollback(ctx)
	session, err := scanSession(tx.QueryRow(ctx, `SELECT `+sessionColumns+`
		FROM sessions
		WHERE runner_id=$1 AND worker_id<>$2
		  AND state IN ('provisioning','running','pausing','paused','waiting_approval','cancelling')
		  AND coalesce(runtime_lease_expires_at, 'epoch'::timestamptz) < now()
		ORDER BY updated_at
		FOR UPDATE SKIP LOCKED LIMIT 1`, runnerID, workerID))
	if err != nil {
		return domain.RuntimeJob{}, err
	}
	session.WorkerID = workerID
	session.LeaseExpiresAt = &leaseUntil
	session.Version++
	session.UpdatedAt = time.Now().UTC()
	if _, err := tx.Exec(ctx, `
		UPDATE sessions SET worker_id=$2, runtime_lease_expires_at=$3,
			version=$4, updated_at=$5 WHERE id=$1`,
		session.ID, workerID, leaseUntil, session.Version, session.UpdatedAt); err != nil {
		return domain.RuntimeJob{}, err
	}
	agent, err := scanAgent(tx.QueryRow(ctx, `
		SELECT id, organization_id, workspace_id, name, version, manifest, digest, created_by, created_at
		FROM agent_versions WHERE id=$1`, session.AgentVersionID))
	if err != nil {
		return domain.RuntimeJob{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return domain.RuntimeJob{}, err
	}
	return domain.RuntimeJob{Session: session, Agent: agent, Recovered: true,
		TraceContext: session.TraceContext}, nil
}

func (p *Postgres) RenewRuntimeLeases(ctx context.Context, workerID, runnerID string, leaseUntil time.Time) error {
	_, err := p.pool.Exec(ctx, `
		UPDATE sessions SET runtime_lease_expires_at=$3
		WHERE worker_id=$1 AND runner_id=$2
		  AND state IN ('provisioning','running','pausing','paused','waiting_approval','cancelling')`,
		workerID, runnerID, leaseUntil)
	return err
}

func (p *Postgres) RequeueRuntimeSession(ctx context.Context, sessionID, workerID string) (domain.Session, error) {
	session, err := scanSession(p.pool.QueryRow(ctx, `
		UPDATE sessions SET state='queued', worker_id='', runner_id='',
			runtime_lease_expires_at=NULL, version=version+1, updated_at=now()
		WHERE id=$1 AND worker_id=$2
		  AND state IN ('provisioning','running','pausing','paused','waiting_approval','cancelling')
		RETURNING `+sessionColumns, sessionID, workerID))
	if errors.Is(err, ErrNotFound) {
		return domain.Session{}, ErrConflict
	}
	return session, err
}

func (p *Postgres) ValidateAgentToken(ctx context.Context, sessionID, token string) error {
	var expected string
	err := p.pool.QueryRow(ctx, `SELECT token_hash FROM agent_tokens WHERE session_id=$1`, sessionID).Scan(&expected)
	if err != nil || expected != auth.TokenHash(token) {
		return ErrForbidden
	}
	return nil
}

func scanEvent(row pgx.Row) (domain.Event, error) {
	var event domain.Event
	err := row.Scan(&event.ID, &event.SessionID, &event.Sequence, &event.SchemaVersion,
		&event.Type, &event.OccurredAt, &event.Actor.Type, &event.Actor.ID,
		&event.Payload, &event.TraceID, &event.ClientEventID)
	return event, mapPGError(err)
}

const eventColumns = `id, session_id, sequence, schema_version, type, occurred_at,
	actor_type, coalesce(actor_id,''), payload, coalesce(trace_id,''), coalesce(client_event_id,'')`

func (p *Postgres) AppendEvent(ctx context.Context, event domain.Event) (domain.Event, error) {
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return domain.Event{}, err
	}
	defer tx.Rollback(ctx)
	var orgID string
	if err := tx.QueryRow(ctx, `SELECT organization_id FROM sessions WHERE id=$1 FOR UPDATE`, event.SessionID).Scan(&orgID); err != nil {
		return domain.Event{}, mapPGError(err)
	}
	if event.ClientEventID != "" {
		existing, err := scanEvent(tx.QueryRow(ctx, `SELECT `+eventColumns+`
			FROM session_events WHERE session_id=$1 AND client_event_id=$2`,
			event.SessionID, event.ClientEventID))
		if err == nil {
			return existing, nil
		}
		if !errors.Is(err, ErrNotFound) {
			return domain.Event{}, err
		}
	}
	if err := tx.QueryRow(ctx, `
		SELECT coalesce(max(sequence),0)+1 FROM session_events WHERE session_id=$1`,
		event.SessionID).Scan(&event.Sequence); err != nil {
		return domain.Event{}, err
	}
	_, err = tx.Exec(ctx, `
		INSERT INTO session_events
		(id, organization_id, session_id, sequence, schema_version, type, occurred_at,
		 actor_type, actor_id, payload, trace_id, client_event_id)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,nullif($9,''),$10,nullif($11,''),nullif($12,''))`,
		event.ID, orgID, event.SessionID, event.Sequence, event.SchemaVersion, event.Type,
		event.OccurredAt, event.Actor.Type, event.Actor.ID, event.Payload, event.TraceID,
		event.ClientEventID)
	if err != nil {
		return domain.Event{}, mapPGError(err)
	}
	data, _ := json.Marshal(event)
	if _, err := tx.Exec(ctx, `INSERT INTO outbox(topic,key,payload) VALUES ('session.event',$1,$2)`,
		event.SessionID, data); err != nil {
		return domain.Event{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return domain.Event{}, err
	}
	return event, nil
}

func (p *Postgres) Events(ctx context.Context, sessionID string, after int64, limit int) ([]domain.Event, error) {
	if limit <= 0 || limit > 1000 {
		limit = 500
	}
	rows, err := p.pool.Query(ctx, `SELECT `+eventColumns+`
		FROM session_events WHERE session_id=$1 AND sequence>$2 ORDER BY sequence LIMIT $3`,
		sessionID, after, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []domain.Event
	for rows.Next() {
		event, err := scanEvent(rows)
		if err != nil {
			return nil, err
		}
		result = append(result, event)
	}
	return result, rows.Err()
}

const commandColumns = `id, session_id, type, expected_version, payload,
	actor_type, actor_id, created_at, acknowledged_at`

func scanSessionCommand(row pgx.Row) (domain.SessionCommand, error) {
	var command domain.SessionCommand
	err := row.Scan(
		&command.ID, &command.SessionID, &command.Type, &command.ExpectedVersion,
		&command.Payload, &command.Actor.Type, &command.Actor.ID,
		&command.CreatedAt, &command.AcknowledgedAt,
	)
	return command, mapPGError(err)
}

func (p *Postgres) CreateSessionCommand(ctx context.Context, command domain.SessionCommand) error {
	tag, err := p.pool.Exec(ctx, `
		INSERT INTO session_commands
			(id,organization_id,session_id,type,expected_version,payload,
			 actor_type,actor_id,created_at)
		SELECT $1,organization_id,id,$3,$4,$5,$6,$7,$8
		FROM sessions WHERE id=$2`,
		command.ID, command.SessionID, command.Type, command.ExpectedVersion,
		command.Payload, command.Actor.Type, command.Actor.ID, command.CreatedAt)
	if err != nil {
		return mapPGError(err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

func (p *Postgres) PendingSessionCommands(ctx context.Context, sessionID string, limit int) ([]domain.SessionCommand, error) {
	if limit <= 0 || limit > 1000 {
		limit = 500
	}
	rows, err := p.pool.Query(ctx, `SELECT `+commandColumns+`
		FROM session_commands
		WHERE session_id=$1 AND acknowledged_at IS NULL
		ORDER BY created_at,id LIMIT $2`, sessionID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []domain.SessionCommand
	for rows.Next() {
		command, err := scanSessionCommand(rows)
		if err != nil {
			return nil, err
		}
		result = append(result, command)
	}
	return result, rows.Err()
}

func (p *Postgres) AcknowledgeSessionCommand(ctx context.Context, sessionID, commandID string) error {
	tag, err := p.pool.Exec(ctx, `
		UPDATE session_commands SET acknowledged_at=coalesce(acknowledged_at,now())
		WHERE id=$1 AND session_id=$2`, commandID, sessionID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

func (p *Postgres) CreateApproval(ctx context.Context, approval domain.Approval) error {
	var orgID string
	if err := p.pool.QueryRow(ctx, `SELECT organization_id FROM sessions WHERE id=$1`, approval.SessionID).Scan(&orgID); err != nil {
		return mapPGError(err)
	}
	_, err := p.pool.Exec(ctx, `
		INSERT INTO approvals
		(id,organization_id,session_id,tool_name,message,status,requested_at,context)
		VALUES($1,$2,$3,$4,$5,$6,$7,$8)`,
		approval.ID, orgID, approval.SessionID, approval.ToolName, approval.Message,
		approval.Status, approval.RequestedAt, approval.Context)
	return mapPGError(err)
}

func (p *Postgres) ResolveApproval(ctx context.Context, id, userID, decision string) (domain.Approval, error) {
	var approval domain.Approval
	err := p.pool.QueryRow(ctx, `
		UPDATE approvals SET status='resolved', resolved_at=now(), resolved_by=$2, decision=$3
		WHERE id=$1 AND status='pending'
		RETURNING id,session_id,tool_name,message,status,requested_at,resolved_at,
			coalesce(resolved_by::text,''),coalesce(decision,''),coalesce(context,'{}')`,
		id, userID, decision).
		Scan(&approval.ID, &approval.SessionID, &approval.ToolName, &approval.Message,
			&approval.Status, &approval.RequestedAt, &approval.ResolvedAt,
			&approval.ResolvedBy, &approval.Decision, &approval.Context)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Approval{}, ErrConflict
	}
	return approval, err
}

func (p *Postgres) Approval(ctx context.Context, id string) (domain.Approval, error) {
	var approval domain.Approval
	err := p.pool.QueryRow(ctx, `
		SELECT id,session_id,tool_name,message,status,requested_at,resolved_at,
			coalesce(resolved_by::text,''),coalesce(decision,''),coalesce(context,'{}')
		FROM approvals WHERE id=$1`, id).
		Scan(&approval.ID, &approval.SessionID, &approval.ToolName, &approval.Message,
			&approval.Status, &approval.RequestedAt, &approval.ResolvedAt,
			&approval.ResolvedBy, &approval.Decision, &approval.Context)
	return approval, mapPGError(err)
}

func (p *Postgres) CreateArtifact(ctx context.Context, artifact domain.Artifact) error {
	var orgID string
	if err := p.pool.QueryRow(ctx, `SELECT organization_id FROM sessions WHERE id=$1`, artifact.SessionID).Scan(&orgID); err != nil {
		return mapPGError(err)
	}
	_, err := p.pool.Exec(ctx, `
		INSERT INTO artifacts(id,organization_id,session_id,name,content_type,size,sha256,object_key,created_at)
		VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9)`,
		artifact.ID, orgID, artifact.SessionID, artifact.Name, artifact.ContentType,
		artifact.Size, artifact.SHA256, artifact.ObjectKey, artifact.CreatedAt)
	return mapPGError(err)
}

func (p *Postgres) Artifact(ctx context.Context, id string) (domain.Artifact, error) {
	var item domain.Artifact
	err := p.pool.QueryRow(ctx, `
		SELECT id,session_id,name,content_type,size,sha256,object_key,created_at
		FROM artifacts WHERE id=$1`, id).
		Scan(&item.ID, &item.SessionID, &item.Name, &item.ContentType,
			&item.Size, &item.SHA256, &item.ObjectKey, &item.CreatedAt)
	return item, mapPGError(err)
}

func (p *Postgres) ListArtifacts(ctx context.Context, sessionID string) ([]domain.Artifact, error) {
	rows, err := p.pool.Query(ctx, `
		SELECT id,session_id,name,content_type,size,sha256,object_key,created_at
		FROM artifacts WHERE session_id=$1 ORDER BY created_at`, sessionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []domain.Artifact
	for rows.Next() {
		var item domain.Artifact
		if err := rows.Scan(&item.ID, &item.SessionID, &item.Name, &item.ContentType,
			&item.Size, &item.SHA256, &item.ObjectKey, &item.CreatedAt); err != nil {
			return nil, err
		}
		result = append(result, item)
	}
	return result, rows.Err()
}

func (p *Postgres) CreateCheckpoint(ctx context.Context, checkpoint domain.Checkpoint) error {
	var orgID string
	if err := p.pool.QueryRow(ctx, `SELECT organization_id FROM sessions WHERE id=$1`, checkpoint.SessionID).Scan(&orgID); err != nil {
		return mapPGError(err)
	}
	_, err := p.pool.Exec(ctx, `
		INSERT INTO checkpoints(id,organization_id,session_id,agent_version_id,format,object_key,sha256,created_at)
		VALUES($1,$2,$3,$4,$5,$6,$7,$8)`,
		checkpoint.ID, orgID, checkpoint.SessionID, checkpoint.AgentVersionID,
		checkpoint.Format, checkpoint.ObjectKey, checkpoint.SHA256, checkpoint.CreatedAt)
	return mapPGError(err)
}

func (p *Postgres) Checkpoint(ctx context.Context, id string) (domain.Checkpoint, error) {
	var item domain.Checkpoint
	err := p.pool.QueryRow(ctx, `
		SELECT id,session_id,agent_version_id,format,object_key,sha256,created_at
		FROM checkpoints WHERE id=$1`, id).
		Scan(&item.ID, &item.SessionID, &item.AgentVersionID, &item.Format,
			&item.ObjectKey, &item.SHA256, &item.CreatedAt)
	return item, mapPGError(err)
}

func (p *Postgres) ListCheckpoints(ctx context.Context, sessionID string) ([]domain.Checkpoint, error) {
	rows, err := p.pool.Query(ctx, `
		SELECT id,session_id,agent_version_id,format,object_key,sha256,created_at
		FROM checkpoints WHERE session_id=$1 ORDER BY created_at DESC`, sessionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []domain.Checkpoint
	for rows.Next() {
		var item domain.Checkpoint
		if err := rows.Scan(&item.ID, &item.SessionID, &item.AgentVersionID, &item.Format,
			&item.ObjectKey, &item.SHA256, &item.CreatedAt); err != nil {
			return nil, err
		}
		result = append(result, item)
	}
	return result, rows.Err()
}

func (p *Postgres) RecordAudit(ctx context.Context, orgID, actorID, action, target string, metadata json.RawMessage) error {
	targetType, targetID := target, ""
	if parts := strings.SplitN(target, ":", 2); len(parts) == 2 {
		targetType, targetID = parts[0], parts[1]
	}
	if len(metadata) == 0 {
		metadata = json.RawMessage(`{}`)
	}
	_, err := p.pool.Exec(ctx, `
		INSERT INTO audit_log(organization_id,actor_id,action,target_type,target_id,metadata)
		VALUES(nullif($1,'')::uuid,$2,$3,$4,$5,$6)`,
		orgID, actorID, action, targetType, targetID, metadata)
	return err
}

func (p *Postgres) ListAudit(ctx context.Context, organizationID string, limit int) ([]domain.AuditEntry, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	rows, err := p.pool.Query(ctx, `
		SELECT a.id,a.organization_id,a.actor_id,coalesce(u.name,''),a.action,
		       a.target_type,a.target_id,a.metadata,a.occurred_at
		FROM audit_log a
		LEFT JOIN users u ON u.id::text=a.actor_id
		WHERE a.organization_id=$1
		ORDER BY a.id DESC
		LIMIT $2`, organizationID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []domain.AuditEntry
	for rows.Next() {
		var item domain.AuditEntry
		if err := rows.Scan(&item.ID, &item.OrganizationID, &item.ActorID, &item.ActorName,
			&item.Action, &item.TargetType, &item.TargetID, &item.Metadata, &item.OccurredAt); err != nil {
			return nil, err
		}
		result = append(result, item)
	}
	return result, rows.Err()
}
