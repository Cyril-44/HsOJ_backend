package social

import (
	"context"

	"github.com/google/uuid"
)

// Each tab owns a separate lease. The expiry bounds stale presence after a
// process crash, while a normal disconnect releases only this stream.
func (s *Service) RenewChatConnection(ctx context.Context, id, actor uuid.UUID) error {
	_, err := s.DB.ExecContext(ctx, `
		INSERT INTO community.chat_connections (id, user_id, expires_at)
		VALUES ($1, $2, now() + interval '50 seconds')
		ON CONFLICT (id) DO UPDATE SET expires_at = excluded.expires_at`, id, actor)
	return err
}

func (s *Service) CloseChatConnection(ctx context.Context, id uuid.UUID) error {
	_, err := s.DB.ExecContext(ctx, `
		DELETE FROM community.chat_connections WHERE id = $1 OR expires_at <= now()`, id)
	return err
}

// OnlinePeers includes existing contacts and the single selected recipient
// so a new conversation works before either participant sends a message.
func (s *Service) OnlinePeers(ctx context.Context, actor, selected uuid.UUID) ([]uuid.UUID, error) {
	rows, err := s.DB.QueryContext(ctx, `
		WITH peers AS (
			SELECT high_user_id AS id FROM community.chat_conversations WHERE low_user_id = $1
			UNION ALL
			SELECT low_user_id FROM community.chat_conversations WHERE high_user_id = $1
			UNION ALL SELECT $2::uuid
		)
		SELECT DISTINCT p.id FROM peers p
		JOIN community.chat_connections c ON c.user_id = p.id AND c.expires_at > now()
		JOIN auth.users u ON u.id = p.id AND u.is_active
		WHERE p.id <> $1 ORDER BY p.id`, actor, selected)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	online := []uuid.UUID{}
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		online = append(online, id)
	}
	return online, rows.Err()
}
