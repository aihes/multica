package lark

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/multica-ai/multica/server/internal/integrations/channel"
	"github.com/multica-ai/multica/server/internal/integrations/channel/engine"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

const (
	guestTestWorkspaceID = "6a71e000-0000-4000-8000-000000000001"
	guestTestAgentID     = "6a71e000-0000-4000-8000-000000000002"
	guestTestInstallerID = "6a71e000-0000-4000-8000-000000000003"
	guestTestAppID       = "cli_channel_guest_identity_test"
)

func seedGuestIdentityInstallation(t *testing.T) (*ChannelGuestIdentityService, engine.ResolvedInstallation) {
	t.Helper()
	pool := channelScopeTestDB(t)
	ctx := context.Background()
	clean := func() {
		_, _ = pool.Exec(context.Background(), `
			DELETE FROM "user"
			WHERE id IN (
				SELECT b.multica_user_id
				FROM channel_user_binding b
				JOIN channel_installation i ON i.id=b.installation_id
				WHERE i.config->>'app_id' = $1
			)
		`, guestTestAppID)
		_, _ = pool.Exec(context.Background(), `
			DELETE FROM channel_user_binding
			WHERE installation_id IN (
				SELECT id FROM channel_installation WHERE config->>'app_id' = $1
			)
		`, guestTestAppID)
		_, _ = pool.Exec(context.Background(), `DELETE FROM channel_installation WHERE config->>'app_id' = $1`, guestTestAppID)
	}
	clean()
	t.Cleanup(clean)

	var installationID string
	if err := pool.QueryRow(ctx, `
		INSERT INTO channel_installation (
			workspace_id, agent_id, channel_type, config, installer_user_id, status
		) VALUES ($1, $2, 'feishu', jsonb_build_object('app_id', $3::text), $4, 'active')
		RETURNING id
	`, guestTestWorkspaceID, guestTestAgentID, guestTestAppID, guestTestInstallerID).Scan(&installationID); err != nil {
		t.Fatalf("seed guest installation: %v", err)
	}
	inst := engine.ResolvedInstallation{
		ID:              util.MustParseUUID(installationID),
		WorkspaceID:     util.MustParseUUID(guestTestWorkspaceID),
		AgentID:         util.MustParseUUID(guestTestAgentID),
		InstallerUserID: util.MustParseUUID(guestTestInstallerID),
		Active:          true,
	}
	return NewChannelGuestIdentityService(db.New(pool), pool), inst
}

func TestFeishuIdentityResolverAutoProvisionsOnlyWhenEnabled(t *testing.T) {
	service, inst := seedGuestIdentityInstallation(t)
	pool := service.tx.(*pgxpool.Pool)
	store := NewChannelStore(db.New(pool))
	msg := channel.InboundMessage{Source: channel.Source{SenderID: "ou_resolver_guest"}}

	disabled := &feishuIdentityResolver{store: store}
	if _, err := disabled.ResolveSender(context.Background(), inst, msg); !errors.Is(err, engine.ErrSenderUnbound) {
		t.Fatalf("disabled ResolveSender error = %v, want ErrSenderUnbound", err)
	}

	enabled := &feishuIdentityResolver{store: store, allowChannelGuests: true, guestIdentity: service}
	identity, err := enabled.ResolveSender(context.Background(), inst, msg)
	if err != nil {
		t.Fatalf("enabled ResolveSender: %v", err)
	}
	if identity.Kind != engine.IdentityKindChannelGuest || !identity.UserID.Valid {
		t.Fatalf("identity = %#v, want channel guest", identity)
	}

	if _, err := disabled.ResolveSender(context.Background(), inst, msg); !errors.Is(err, engine.ErrSenderNotMember) {
		t.Fatalf("disabled existing guest error = %v, want ErrSenderNotMember", err)
	}
}

func TestChannelGuestIdentityResolveOrCreateIsStableAndHasNoMembership(t *testing.T) {
	service, inst := seedGuestIdentityInstallation(t)
	ctx := context.Background()

	first, err := service.ResolveOrCreate(ctx, inst, "ou_guest_stable")
	if err != nil {
		t.Fatalf("ResolveOrCreate(first): %v", err)
	}
	second, err := service.ResolveOrCreate(ctx, inst, "ou_guest_stable")
	if err != nil {
		t.Fatalf("ResolveOrCreate(second): %v", err)
	}
	if first.MulticaUserID != second.MulticaUserID || first.ID != second.ID {
		t.Fatalf("guest identity changed: first=%#v second=%#v", first, second)
	}
	if first.IdentityKind != ChannelGuestIdentityKind {
		t.Fatalf("identity_kind = %q, want %q", first.IdentityKind, ChannelGuestIdentityKind)
	}

	user, err := service.queries.GetUser(ctx, first.MulticaUserID)
	if err != nil {
		t.Fatalf("load guest user: %v", err)
	}
	email, name := user.Email, user.Name
	if !IsChannelGuestEmail(email) || strings.Contains(email, "ou_guest_stable") || strings.Contains(name, "ou_guest_stable") {
		t.Fatalf("guest profile is not opaque: name=%q email=%q", name, email)
	}
	var memberships int
	if err := service.tx.(*pgxpool.Pool).QueryRow(ctx, `SELECT count(*) FROM member WHERE workspace_id=$1 AND user_id=$2`, inst.WorkspaceID, first.MulticaUserID).Scan(&memberships); err != nil {
		t.Fatalf("count guest memberships: %v", err)
	}
	if memberships != 0 {
		t.Fatalf("guest memberships = %d, want 0", memberships)
	}
}

func TestChannelGuestIdentityConcurrentFirstContactCreatesOneUser(t *testing.T) {
	service, inst := seedGuestIdentityInstallation(t)
	ctx := context.Background()
	const workers = 8

	results := make(chan UserBinding, workers)
	errs := make(chan error, workers)
	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			binding, err := service.ResolveOrCreate(ctx, inst, "ou_guest_concurrent")
			if err != nil {
				errs <- err
				return
			}
			results <- binding
		}()
	}
	wg.Wait()
	close(results)
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent ResolveOrCreate: %v", err)
	}
	var userID string
	for result := range results {
		got := util.UUIDToString(result.MulticaUserID)
		if userID == "" {
			userID = got
		} else if got != userID {
			t.Fatalf("concurrent identities differ: %q vs %q", got, userID)
		}
	}

	pool := service.tx.(*pgxpool.Pool)
	_, email := channelGuestProfile(inst.ID, "ou_guest_concurrent")
	var users, bindings int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM "user" WHERE email=$1`, email).Scan(&users); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM channel_user_binding WHERE installation_id=$1 AND channel_user_id=$2`, inst.ID, "ou_guest_concurrent").Scan(&bindings); err != nil {
		t.Fatal(err)
	}
	if users != 1 || bindings != 1 {
		t.Fatalf("users=%d bindings=%d, want 1/1", users, bindings)
	}
}

func TestChannelGuestIdentityRejectsRevokedInstallation(t *testing.T) {
	service, inst := seedGuestIdentityInstallation(t)
	pool := service.tx.(*pgxpool.Pool)
	if _, err := pool.Exec(context.Background(), `UPDATE channel_installation SET status='revoked' WHERE id=$1`, inst.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := service.ResolveOrCreate(context.Background(), inst, "ou_revoked_guest"); err == nil || !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("ResolveOrCreate(revoked) error = %v", err)
	}
}

func TestChannelGuestBindingPromotesToVerifiedMemberButCannotTransfer(t *testing.T) {
	service, inst := seedGuestIdentityInstallation(t)
	pool := service.tx.(*pgxpool.Pool)
	ctx := context.Background()
	guest, err := service.ResolveOrCreate(ctx, inst, "ou_guest_promote")
	if err != nil {
		t.Fatalf("ResolveOrCreate: %v", err)
	}

	if _, err := pool.Exec(ctx, `
		INSERT INTO workspace (id, name, slug)
		VALUES ($1, 'Guest promotion test', 'guest-promotion-test')
		ON CONFLICT (id) DO NOTHING
	`, inst.WorkspaceID); err != nil {
		t.Fatalf("seed workspace: %v", err)
	}
	var memberUserID, otherUserID string
	if err := pool.QueryRow(ctx, `
		INSERT INTO "user" (name, email) VALUES ('Verified member', 'verified-guest-promotion@users.invalid')
		RETURNING id
	`).Scan(&memberUserID); err != nil {
		t.Fatalf("seed verified user: %v", err)
	}
	if err := pool.QueryRow(ctx, `
		INSERT INTO "user" (name, email) VALUES ('Other member', 'other-guest-promotion@users.invalid')
		RETURNING id
	`).Scan(&otherUserID); err != nil {
		t.Fatalf("seed other user: %v", err)
	}
	for _, userID := range []string{memberUserID, otherUserID} {
		if _, err := pool.Exec(ctx, `INSERT INTO member (workspace_id, user_id, role) VALUES ($1, $2, 'member')`, inst.WorkspaceID, userID); err != nil {
			t.Fatalf("seed member: %v", err)
		}
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM workspace WHERE id=$1`, inst.WorkspaceID)
		_, _ = pool.Exec(context.Background(), `DELETE FROM "user" WHERE id = ANY($1::uuid[])`, []string{memberUserID, otherUserID})
	})

	binder := NewBindingTokenService(db.New(pool), pool)
	if err := binder.BindInstallerTx(ctx, nil, InstallerBindParams{
		WorkspaceID:    inst.WorkspaceID,
		InstallationID: inst.ID,
		MulticaUserID:  util.MustParseUUID(memberUserID),
		LarkOpenID:     OpenID("ou_guest_promote"),
	}); err != nil {
		t.Fatalf("BindInstallerTx(promote): %v", err)
	}

	bound, err := NewChannelStore(db.New(pool)).GetLarkUserBindingByOpenID(ctx, GetUserBindingByOpenIDParams{
		InstallationID: inst.ID,
		ChannelUserID:  "ou_guest_promote",
	})
	if err != nil {
		t.Fatalf("load promoted binding: %v", err)
	}
	if got := util.UUIDToString(bound.MulticaUserID); got != memberUserID || bound.IdentityKind != "" {
		t.Fatalf("promoted binding user=%q kind=%q, want member %q", got, bound.IdentityKind, memberUserID)
	}
	if bound.MulticaUserID == guest.MulticaUserID {
		t.Fatal("guest binding still points at shadow user after promotion")
	}

	err = binder.BindInstallerTx(ctx, nil, InstallerBindParams{
		WorkspaceID:    inst.WorkspaceID,
		InstallationID: inst.ID,
		MulticaUserID:  util.MustParseUUID(otherUserID),
		LarkOpenID:     OpenID("ou_guest_promote"),
	})
	if !errors.Is(err, ErrBindingAlreadyAssigned) {
		t.Fatalf("ordinary transfer error = %v, want ErrBindingAlreadyAssigned", err)
	}
}
