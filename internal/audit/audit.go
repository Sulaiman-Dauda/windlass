// Package audit writes the append-only audit log (principle 15). Failures
// are logged, never fatal: an audit hiccup must not break the operation it
// describes.
package audit

import (
	"context"
	"database/sql"
	"encoding/json"
	"log/slog"

	"github.com/windlass-dev/windlass/internal/auth"
	"github.com/windlass-dev/windlass/internal/store/db"
)

type Log struct {
	q      *db.Queries
	logger *slog.Logger
}

func New(q *db.Queries, logger *slog.Logger) *Log {
	return &Log{q: q, logger: logger}
}

// Write records an action. userID may be 0 for unauthenticated actions
// (e.g. failed logins); detail is JSON-serialized when non-nil. When the
// request came in on an API token, the entry names that token too.
func (l *Log) Write(ctx context.Context, userID int64, action, resourceType, resourceID, ip string, detail any) {
	var detailStr sql.NullString
	if detail != nil {
		if b, err := json.Marshal(detail); err == nil {
			detailStr = sql.NullString{String: string(b), Valid: true}
		}
	}
	var tokenID sql.NullInt64
	if t, ok := auth.TokenFrom(ctx); ok {
		tokenID = sql.NullInt64{Int64: t.ID, Valid: true}
	}
	attrs := []any{
		"action", action,
		"resource_type", resourceType,
		"ip", ip,
	}
	// Failed login IDs contain user supplied email text and may contain secrets.
	if action != "auth.login_failed" && action != "auth.totp_failed" {
		attrs = append(attrs, "resource_id", resourceID)
	}
	if userID != 0 {
		attrs = append(attrs, "user_id", userID)
	}
	if tokenID.Valid {
		attrs = append(attrs, "token_id", tokenID.Int64)
	}
	err := l.q.InsertAudit(ctx, db.InsertAuditParams{
		UserID:       sql.NullInt64{Int64: userID, Valid: userID != 0},
		TokenID:      tokenID,
		Action:       action,
		ResourceType: sql.NullString{String: resourceType, Valid: resourceType != ""},
		ResourceID:   sql.NullString{String: resourceID, Valid: resourceID != ""},
		Ip:           sql.NullString{String: ip, Valid: ip != ""},
		Detail:       detailStr,
	})
	if err != nil {
		l.logger.Error("audit write failed", append(attrs, "error", err)...)
		return
	}
	l.logger.Info("audit", attrs...)
}
