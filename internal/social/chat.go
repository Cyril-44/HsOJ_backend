package social

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
)

type Message struct {
	ID             uuid.UUID `json:"id"`
	ConversationID uuid.UUID `json:"conversationId"`
	Sequence       int64     `json:"sequence"`
	SenderID       uuid.UUID `json:"senderId"`
	ClientID       uuid.UUID `json:"clientId"`
	Body           string    `json:"body"`
	CreatedAt      time.Time `json:"createdAt"`
}
type Conversation struct {
	ID           uuid.UUID `json:"id"`
	PeerID       uuid.UUID `json:"peerId"`
	PeerName     string    `json:"peerName"`
	LastSequence int64     `json:"lastSequence"`
	Preview      string    `json:"preview"`
	UpdatedAt    time.Time `json:"updatedAt"`
}

const messageColumns = `m.id,m.conversation_id,m.sequence,m.sender_id,m.client_id,m.body,m.created_at`

func (s *Service) ConversationWith(ctx context.Context, actor, peer uuid.UUID) (*Conversation, error) {
	if peer == uuid.Nil || actor == peer {
		return nil, ErrInvalid
	}
	var c Conversation
	err := s.DB.QueryRowContext(ctx, `SELECT c.id,u.id,u.display_name,c.last_sequence,left(m.body,120),c.updated_at FROM community.chat_conversations c JOIN auth.users u ON u.id=$2 JOIN community.chat_messages m ON m.conversation_id=c.id AND m.sequence=c.last_sequence WHERE (c.low_user_id=$1 AND c.high_user_id=$2) OR (c.high_user_id=$1 AND c.low_user_id=$2)`, actor, peer).Scan(&c.ID, &c.PeerID, &c.PeerName, &c.LastSequence, &c.Preview, &c.UpdatedAt)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	return &c, err
}

func scanMessage(row scanner) (Message, error) {
	var m Message
	err := row.Scan(&m.ID, &m.ConversationID, &m.Sequence, &m.SenderID, &m.ClientID, &m.Body, &m.CreatedAt)
	return m, missing(err)
}
func (s *Service) Send(ctx context.Context, actor, peer, client uuid.UUID, body string) (Message, error) {
	if actor == peer || peer == uuid.Nil || client == uuid.Nil || !validBody(body, 65536) {
		return Message{}, ErrInvalid
	}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return Message{}, err
	}
	defer tx.Rollback()
	low, high := actor, peer
	if strings.Compare(low.String(), high.String()) > 0 {
		low, high = high, low
	}
	var valid int
	if err = tx.QueryRowContext(ctx, `SELECT count(*) FROM auth.users WHERE id IN($1,$2) AND is_active`, actor, peer).Scan(&valid); err != nil {
		return Message{}, err
	}
	if valid != 2 {
		return Message{}, ErrForbidden
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO community.chat_conversations(id,low_user_id,high_user_id)VALUES($1,$2,$3) ON CONFLICT(low_user_id,high_user_id) DO NOTHING`, uuid.New(), low, high)
	if err != nil {
		return Message{}, err
	}
	var conversation uuid.UUID
	if err = tx.QueryRowContext(ctx, `SELECT id FROM community.chat_conversations WHERE low_user_id=$1 AND high_user_id=$2 FOR UPDATE`, low, high).Scan(&conversation); err != nil {
		return Message{}, err
	}
	existing, err := scanMessage(tx.QueryRowContext(ctx, `SELECT `+messageColumns+` FROM community.chat_messages m WHERE sender_id=$1 AND client_id=$2`, actor, client))
	if err == nil {
		if existing.ConversationID != conversation || existing.Body != body {
			return Message{}, ErrConflict
		}
		return existing, nil
	}
	if err != ErrNotFound {
		return Message{}, err
	}
	m := Message{ID: uuid.New(), ConversationID: conversation, SenderID: actor, ClientID: client, Body: body, CreatedAt: time.Now().UTC()}
	if err = tx.QueryRowContext(ctx, `UPDATE community.chat_conversations SET last_sequence=last_sequence+1,updated_at=$2 WHERE id=$1 RETURNING last_sequence`, conversation, m.CreatedAt).Scan(&m.Sequence); err != nil {
		return m, err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO community.chat_messages(id,conversation_id,sequence,sender_id,client_id,body,created_at)VALUES($1,$2,$3,$4,$5,$6,$7)`, m.ID, conversation, m.Sequence, actor, client, body, m.CreatedAt)
	if err != nil {
		var conflict *pgconn.PgError
		if errors.As(err, &conflict) && conflict.Code == "23505" {
			return m, ErrConflict
		}
		return m, err
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO community.chat_outbox(message_id)VALUES($1)`, m.ID); err != nil {
		return m, err
	}
	return m, tx.Commit()
}
func (s *Service) Conversations(ctx context.Context, actor uuid.UUID, page, size int) (Page[Conversation], error) {
	page, size = Bounds(page, size)
	out := Page[Conversation]{Items: []Conversation{}, Page: page, PageSize: size}
	tx, err := s.DB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return out, err
	}
	defer tx.Rollback()
	if err = tx.QueryRowContext(ctx, `SELECT count(*) FROM community.chat_conversations WHERE low_user_id=$1 OR high_user_id=$1`, actor).Scan(&out.Total); err != nil {
		return out, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT c.id,u.id,u.display_name,c.last_sequence,left(m.body,120),c.updated_at FROM community.chat_conversations c JOIN auth.users u ON u.id=CASE WHEN c.low_user_id=$1 THEN c.high_user_id ELSE c.low_user_id END JOIN community.chat_messages m ON m.conversation_id=c.id AND m.sequence=c.last_sequence WHERE c.low_user_id=$1 OR c.high_user_id=$1 ORDER BY c.updated_at DESC,c.id DESC LIMIT $2 OFFSET $3`, actor, size, (page-1)*size)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var c Conversation
		if err = rows.Scan(&c.ID, &c.PeerID, &c.PeerName, &c.LastSequence, &c.Preview, &c.UpdatedAt); err != nil {
			return out, err
		}
		out.Items = append(out.Items, c)
	}
	return out, rows.Err()
}
func (s *Service) Messages(ctx context.Context, actor, id uuid.UUID, before int64, q string, size int) ([]Message, error) {
	_, size = Bounds(1, size)
	if before < 0 || !validText(q, 128) {
		return nil, ErrInvalid
	}
	var can bool
	if err := s.DB.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM community.chat_conversations WHERE id=$1 AND (low_user_id=$2 OR high_user_id=$2))`, id, actor).Scan(&can); err != nil {
		return nil, err
	}
	if !can {
		return nil, ErrNotFound
	}
	rows, err := s.DB.QueryContext(ctx, `SELECT `+messageColumns+` FROM community.chat_messages m WHERE conversation_id=$1 AND ($2=0 OR sequence<$2) AND ($3='' OR strpos(lower(body),lower($3))>0) ORDER BY sequence DESC LIMIT $4`, id, before, q, size)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Message{}
	for rows.Next() {
		m, err := scanMessage(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// IsChannelPermissionError reports whether Redis rejected a Pub/Sub command due
// to missing channel ACL permissions (NOPERM).
func IsChannelPermissionError(err error) bool {
	return err != nil && strings.Contains(strings.ToUpper(err.Error()), "NOPERM")
}

// ConversationSequences returns the current last_sequence for every conversation
// involving actor, using the low_user_id and high_user_id indexes directly.
func (s *Service) ConversationSequences(ctx context.Context, actor uuid.UUID) (map[uuid.UUID]int64, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT id,last_sequence FROM community.chat_conversations WHERE low_user_id=$1 UNION ALL SELECT id,last_sequence FROM community.chat_conversations WHERE high_user_id=$1`, actor)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[uuid.UUID]int64)
	for rows.Next() {
		var id uuid.UUID
		var seq int64
		if err := rows.Scan(&id, &seq); err != nil {
			return nil, err
		}
		out[id] = seq
	}
	return out, rows.Err()
}

// A transactional outbox closes the database-commit/publish gap. Notifications
// may repeat; clients reconcile immutable sequence numbers against SQL history.
func (s *Service) Dispatch(ctx context.Context) error {
	if s.Redis == nil {
		return nil
	}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, `SELECT o.message_id,m.conversation_id,m.sequence,c.low_user_id,c.high_user_id FROM community.chat_outbox o JOIN community.chat_messages m ON m.id=o.message_id JOIN community.chat_conversations c ON c.id=m.conversation_id WHERE o.published_at IS NULL ORDER BY m.created_at LIMIT 50 FOR UPDATE OF o SKIP LOCKED`)
	if err != nil {
		return err
	}
	type notice struct {
		ID, Conversation, Low, High uuid.UUID
		Sequence                    int64
	}
	pending := []notice{}
	for rows.Next() {
		var n notice
		if err = rows.Scan(&n.ID, &n.Conversation, &n.Sequence, &n.Low, &n.High); err != nil {
			rows.Close()
			return err
		}
		pending = append(pending, n)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	for _, n := range pending {
		payload, _ := json.Marshal(map[string]any{"conversationId": n.Conversation, "sequence": n.Sequence})
		for _, user := range []uuid.UUID{n.Low, n.High} {
			if err = s.Redis.Publish(ctx, s.Prefix+user.String(), payload).Err(); err != nil {
				return err
			}
		}
		if _, err = tx.ExecContext(ctx, `UPDATE community.chat_outbox SET published_at=now() WHERE message_id=$1`, n.ID); err != nil {
			return err
		}
	}
	return tx.Commit()
}
func (s *Service) Run(ctx context.Context) {
	if s.DB == nil || s.Redis == nil {
		return
	}
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	noPermActive := false
	var nextNoPermRetry time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			if noPermActive && now.Before(nextNoPermRetry) {
				continue
			}
			operation, cancel := context.WithTimeout(ctx, 3*time.Second)
			err := s.Dispatch(operation)
			cancel()
			if err == nil {
				if noPermActive {
					noPermActive = false
					slog.Info("chat Redis pub/sub channel permission restored")
				}
				continue
			}
			if ctx.Err() != nil {
				return
			}
			if IsChannelPermissionError(err) {
				if !noPermActive {
					noPermActive = true
					slog.Warn("chat Redis pub/sub channel permission missing (&hsoj:chat:*); using SQL SSE fallback until Redis ACL is updated", "error", err)
				}
				nextNoPermRetry = now.Add(60 * time.Second)
				continue
			}
			slog.Warn("chat notifications deferred; SQL messages retained", "error", err)
		}
	}
}
