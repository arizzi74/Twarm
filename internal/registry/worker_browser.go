package registry

import (
	"context"
	"database/sql"
	"errors"

	"github.com/google/uuid"
)

const DefaultBrowserLimit = 2

var ErrBrowserLimitInvalid = errors.New("registry: browser limit must be between 1 and 8")

// SetWorkerBrowserLimit changes admission for future sessions. Existing
// browsers stay attached. Recheck the administrator in the write transaction
// so that revoking a login also fences writes queued behind its revocation.
func (s *Store) SetWorkerBrowserLimit(ctx context.Context, token string, workerID uuid.UUID, limit int) error {
	if limit < 1 || limit > 8 {
		return ErrBrowserLimitInvalid
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if _, err := authorizeWebAdminWrite(ctx, tx, token); err != nil {
		return err
	}
	result, err := tx.Exec(ctx, `UPDATE workers SET browser_limit=$2,updated_at=`+sqliteNow+`
 WHERE worker_id=$1 AND enabled=TRUE`, workerID, limit)
	if err != nil {
		return err
	}
	if result.RowsAffected() != 1 {
		return ErrWorkerNotFound
	}
	if err = tx.Commit(ctx); err != nil {
		return err
	}
	s.notifySessionActivity()
	return nil
}

// WebUIBrowserTarget reads only the selected session and its worker. Browser
// status polling must not load other sessions, histories or dashboard counts.
func (s *Store) WebUIBrowserTarget(ctx context.Context, id uuid.UUID) (AdminSession, AdminWorker, error) {
	var session AdminSession
	var worker AdminWorker
	err := s.pool.QueryRow(ctx, `SELECT s.session_id, s.worker_id, s.runtime_id,
     s.codex_thread_id, COALESCE(s.cwd, ''), r.generation,
     COALESCE(json_extract(w.heartbeat_metadata,'$.supports_interactive_browser')=1,FALSE), w.browser_limit
     FROM sessions s JOIN workers w ON w.worker_id=s.worker_id
     JOIN runtimes r ON r.runtime_id=s.runtime_id AND r.worker_id=s.worker_id
     WHERE s.session_id=$1 AND s.archived=FALSE AND w.enabled=TRUE`, id).
		Scan(&session.ID, &session.WorkerID, &session.RuntimeID, &session.ThreadID, &session.CWD,
			&session.RuntimeGeneration, &worker.SupportsInteractiveBrowser, &worker.BrowserLimit)
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrWebUISessionActionNotFound
	}
	return session, worker, err
}
