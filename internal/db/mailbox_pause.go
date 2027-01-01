package db

import (
	"context"
	"database/sql"
	"errors"
	"strings"
)

// countMailboxMessage runs after binding validation has reserved the writer.
// Compare each side with its own last owner input, not a shared timestamp:
// input on the side with an older clock must release every pair involving it.
func countMailboxMessage(ctx context.Context, tx *sql.Tx, from, to string) error {
	result, err := tx.ExecContext(ctx, `INSERT INTO mailbox_pairs(first_id,second_id,first_owner_ms,second_owner_ms,sent)
SELECT a.id,b.id,a.owner_ms,b.owner_ms,1 FROM mailboxes a JOIN mailboxes b ON a.id<b.id
WHERE a.id IN (?1,?2) AND b.id IN (?1,?2)
ON CONFLICT(first_id,second_id) DO UPDATE SET
 sent=CASE WHEN excluded.first_owner_ms>first_owner_ms OR excluded.second_owner_ms>second_owner_ms THEN 1 ELSE sent+1 END,
 first_owner_ms=excluded.first_owner_ms,second_owner_ms=excluded.second_owner_ms
WHERE sent<20 OR excluded.first_owner_ms>first_owner_ms OR excluded.second_owner_ms>second_owner_ms`,
		strings.TrimPrefix(from, mailboxPrefix), strings.TrimPrefix(to, mailboxPrefix))
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return errors.New("paused after 20 messages without the owner; tell the owner and wait for his answer")
	}
	return nil
}
