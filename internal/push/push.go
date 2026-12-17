// Package push sends activity feed entries to devices through Apple's
// push notification service (APNs).
package push

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"time"

	"github.com/greboid/splitty/internal/activity"
	"github.com/greboid/splitty/internal/auth"
)

type Service struct {
	db     *sql.DB
	client *client
}

func New(db *sql.DB, cfg Config) (*Service, error) {
	c, err := newClient(cfg)
	if err != nil {
		return nil, err
	}
	return &Service{db: db, client: c}, nil
}

// Tokens are hex of no documented length.
var deviceToken = regexp.MustCompile(`^[0-9a-f]{32,200}$`)

// Register serves POST /devices: notifications for the current session's user
// go to this device until the session ends.
func (s *Service) Register(w http.ResponseWriter, r *http.Request) {
	token := r.PostFormValue("token")
	if !deviceToken.MatchString(token) {
		http.Error(w, "bad device token", http.StatusBadRequest)
		return
	}
	if _, err := s.db.Exec(`INSERT INTO push_devices (token, session_hash) VALUES (?, ?)
		ON CONFLICT (token) DO UPDATE SET session_hash = excluded.session_hash`,
		token, auth.SessionHash(r)); err != nil {
		slog.Error("register push device", "error", err)
		http.Error(w, "database error", http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// Notify tells the other members of a group about a new feed entry, in the
// background.
func (s *Service) Notify(groupID, expenseID, actorID int64, typ, detail string) {
	if groupID == 0 {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if err := s.deliver(ctx, groupID, expenseID, actorID, typ, detail); err != nil {
			slog.Error("push notification", "error", err)
		}
	}()
}

func (s *Service) deliver(ctx context.Context, groupID, expenseID, actorID int64, typ, detail string) error {
	group, devices, err := s.recipients(ctx, groupID, actorID)
	if err != nil || len(devices) == 0 {
		return err
	}
	path := fmt.Sprintf("/groups/%d", groupID)
	if expenseID != 0 && typ != activity.ExpenseDeleted {
		path = fmt.Sprintf("/expenses/%d", expenseID)
	}
	payload, err := json.Marshal(notification{
		APS: aps{
			Alert:    alert{Title: truncate(group, 100), Body: truncate(detail, 300)},
			Sound:    "default",
			ThreadID: fmt.Sprintf("group-%d", groupID),
		},
		Path: path,
	})
	if err != nil {
		return err
	}
	var errs []error
	for _, device := range devices {
		err := s.client.send(ctx, device, payload)
		if errors.Is(err, errUnregistered) {
			slog.Info("removing push device", "reason", err)
			_, err = s.db.ExecContext(ctx, `DELETE FROM push_devices WHERE token = ?`, device)
		}
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

type notification struct {
	APS  aps    `json:"aps"`
	Path string `json:"path"` // the page the app opens
}

type aps struct {
	Alert    alert  `json:"alert"`
	Sound    string `json:"sound"`
	ThreadID string `json:"thread-id"`
}

type alert struct {
	Title string `json:"title,omitempty"`
	Body  string `json:"body"`
}

// recipients returns the group's name (empty for direct ledgers, which have
// none) and the devices of everyone in it but the actor.
func (s *Service) recipients(ctx context.Context, groupID, actorID int64) (group string, devices []string, err error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT CASE WHEN g.kind = 'direct' THEN '' ELSE g.name END, d.token, s.expires_at
		FROM groups g
		JOIN memberships m ON m.group_id = g.id
		JOIN users u ON u.id = m.user_id
		JOIN sessions s ON s.user_id = u.id
		JOIN push_devices d ON d.session_hash = s.token_hash
		WHERE g.id = ? AND g.deleted_at IS NULL AND u.id != ? AND u.disabled_at IS NULL`, groupID, actorID)
	if err != nil {
		return "", nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var token string
		var expires time.Time
		if err := rows.Scan(&group, &token, &expires); err != nil {
			return "", nil, err
		}
		if time.Now().Before(expires) {
			devices = append(devices, token)
		}
	}
	return group, devices, rows.Err()
}

// truncate keeps the payload under APNs' 4 KB limit.
func truncate(s string, limit int) string {
	if r := []rune(s); len(r) > limit {
		return string(r[:limit-1]) + "…"
	}
	return s
}
