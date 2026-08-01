package lark

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/multica-ai/multica/server/internal/integrations/channel/engine"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

const (
	ChannelGuestIdentityKind = "channel_guest"
	channelGuestEmailPrefix  = "feishu-guest-"
	channelGuestEmailSuffix  = "@users.invalid"
)

// guestTxStarter is satisfied by *pgxpool.Pool and kept narrow for tests.
type guestTxStarter interface {
	Begin(context.Context) (pgx.Tx, error)
}

// ChannelGuestIdentityService atomically materializes a Feishu sender as a
// stable shadow user plus installation-scoped channel binding. It never adds a
// member row: the resulting principal can invoke the installation's Agent but
// cannot log in to or administer the workspace.
type ChannelGuestIdentityService struct {
	queries *db.Queries
	tx      guestTxStarter
}

func NewChannelGuestIdentityService(queries *db.Queries, tx guestTxStarter) *ChannelGuestIdentityService {
	return &ChannelGuestIdentityService{queries: queries, tx: tx}
}

func (s *ChannelGuestIdentityService) ResolveOrCreate(ctx context.Context, inst engine.ResolvedInstallation, channelUserID string) (UserBinding, error) {
	channelUserID = strings.TrimSpace(channelUserID)
	if s == nil || s.queries == nil || s.tx == nil {
		return UserBinding{}, errors.New("lark: channel guest identity service is unavailable")
	}
	if !inst.ID.Valid || !inst.WorkspaceID.Valid || channelUserID == "" {
		return UserBinding{}, errors.New("lark: channel guest identity is incomplete")
	}

	tx, err := s.tx.Begin(ctx)
	if err != nil {
		return UserBinding{}, fmt.Errorf("begin channel guest identity: %w", err)
	}
	defer tx.Rollback(ctx)
	qtx := s.queries.WithTx(tx)
	store := NewChannelStore(qtx)

	if _, err := qtx.LockChannelInstallationForGuestIdentity(ctx, inst.ID); err != nil {
		return UserBinding{}, fmt.Errorf("lock channel installation: %w", err)
	}
	lookup := GetUserBindingByOpenIDParams{InstallationID: inst.ID, ChannelUserID: channelUserID}
	if existing, err := store.GetLarkUserBindingByOpenID(ctx, lookup); err == nil {
		if err := tx.Commit(ctx); err != nil {
			return UserBinding{}, fmt.Errorf("commit existing channel identity: %w", err)
		}
		return existing, nil
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return UserBinding{}, fmt.Errorf("lookup channel identity: %w", err)
	}

	name, email := channelGuestProfile(inst.ID, channelUserID)
	user, err := qtx.GetUserByEmail(ctx, email)
	if errors.Is(err, pgx.ErrNoRows) {
		user, err = qtx.CreateUser(ctx, db.CreateUserParams{Name: name, Email: email})
	}
	if err != nil {
		return UserBinding{}, fmt.Errorf("create channel guest user: %w", err)
	}

	binding, err := store.CreateLarkUserBinding(ctx, CreateUserBindingParams{
		WorkspaceID:    inst.WorkspaceID,
		MulticaUserID:  user.ID,
		InstallationID: inst.ID,
		ChannelUserID:  channelUserID,
		IdentityKind:   ChannelGuestIdentityKind,
	})
	if err != nil {
		return UserBinding{}, fmt.Errorf("create channel guest binding: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return UserBinding{}, fmt.Errorf("commit channel guest identity: %w", err)
	}
	return binding, nil
}

func channelGuestProfile(installationID pgtype.UUID, channelUserID string) (string, string) {
	h := sha256.New()
	_, _ = h.Write(installationID.Bytes[:])
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(channelUserID))
	digest := hex.EncodeToString(h.Sum(nil))
	return "Feishu user " + digest[:8], channelGuestEmailPrefix + digest + channelGuestEmailSuffix
}

// IsChannelGuestEmail prevents the internal, non-routable placeholder from
// being rendered in an Agent prompt or sent through any mail flow.
func IsChannelGuestEmail(email string) bool {
	email = strings.TrimSpace(strings.ToLower(email))
	return strings.HasPrefix(email, channelGuestEmailPrefix) && strings.HasSuffix(email, channelGuestEmailSuffix)
}
