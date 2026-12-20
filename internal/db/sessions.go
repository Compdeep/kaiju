package db

import (
	"errors"
	"fmt"
	"time"
)

/*
 * Session represents a conversation.
 * desc: Tracks a chat session with its channel, owning user, title, and timestamps
 */
type Session struct {
	ID        string `json:"id"`
	Channel   string `json:"channel"`
	UserID    string `json:"user_id"`
	Title     string `json:"title"`
	CreatedAt int64  `json:"created_at"`
	UpdatedAt int64  `json:"updated_at"`
}

/*
 * Message represents a single message in a conversation.
 * desc: Stores one chat message with its role, content, optional DAG trace, and timestamp
 */
type Message struct {
	ID        int64  `json:"id"`
	SessionID string `json:"session_id"`
	Role      string `json:"role"` // "user", "assistant", "system"
	Content   string `json:"content"`
	DAGTrace  string `json:"dag_trace,omitempty"` // JSON DAG trace, set on assistant messages
	CreatedAt int64  `json:"created_at"`
	// CompactedInto is the id of the summary message that replaced this one,
	// or zero while it is still part of the live conversation. A compacted
	// message is kept and readable; it is simply no longer sent to a model.
	CompactedInto int64 `json:"compacted_into,omitempty"`
}

/*
 * CreateSession creates a new conversation session.
 * desc: Inserts a session row with the current time as both created_at and updated_at
 * param: id - unique session identifier
 * param: channel - the channel or interface this session belongs to
 * param: userID - the owning user's identifier
 * param: title - display title for the session
 * return: error on insertion failure, nil on success
 */
func (d *DB) CreateSession(id, channel, userID, title string) error {
	now := time.Now().Unix()
	_, err := d.conn.Exec(
		`INSERT INTO sessions (id, channel, user_id, title, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?)`,
		id, channel, userID, title, now, now,
	)
	return err
}

/*
 * GetSession returns a session by ID.
 * desc: Looks up a single session row by primary key
 * param: id - the session ID to look up
 * return: pointer to the Session and nil error, or nil and an error if not found
 */
func (d *DB) GetSession(id string) (*Session, error) {
	row := d.conn.QueryRow(
		`SELECT id, channel, user_id, title, created_at, updated_at FROM sessions WHERE id = ?`, id,
	)
	var s Session
	if err := row.Scan(&s.ID, &s.Channel, &s.UserID, &s.Title, &s.CreatedAt, &s.UpdatedAt); err != nil {
		return nil, err
	}
	return &s, nil
}

/*
 * ListSessions returns recent sessions, newest first.
 * desc: Queries sessions ordered by updated_at descending, defaulting to 50 if limit is non-positive
 * param: limit - maximum number of sessions to return (defaults to 50 if <= 0)
 * return: slice of Sessions and nil error, or nil and an error on query failure
 */
func (d *DB) ListSessions(limit int) ([]Session, error) {
	if limit <= 0 {
		limit = 50
	}
	rows, err := d.conn.Query(
		`SELECT id, channel, user_id, title, created_at, updated_at FROM sessions ORDER BY updated_at DESC LIMIT ?`,
		limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var sessions []Session
	for rows.Next() {
		var s Session
		if err := rows.Scan(&s.ID, &s.Channel, &s.UserID, &s.Title, &s.CreatedAt, &s.UpdatedAt); err != nil {
			return nil, err
		}
		sessions = append(sessions, s)
	}
	return sessions, nil
}

/*
 * DeleteSession removes a session and all its messages.
 * desc: Deletes the session row; cascading foreign key removes associated messages
 * param: id - the session ID to delete
 * return: error on query failure, nil on success
 */
func (d *DB) DeleteSession(id string) error {
	_, err := d.conn.Exec(`DELETE FROM sessions WHERE id = ?`, id)
	return err
}

/*
 * AddMessage adds a message to a session and updates the session timestamp.
 * desc: Inserts a message row and bumps the session's updated_at to the current time
 * param: sessionID - the session to add the message to
 * param: role - message role ("user", "assistant", or "system")
 * param: content - the message text content
 * return: the new message's id, and error on insertion or update failure.
 *
 *         The id is how a caller says WHICH message a later write belongs to.
 *         A DAG trace used to be saved against "the newest assistant message in
 *         this session", which is not the same thing: a second run, or the
 *         browser posting its own copy, landed on a row that had nothing to do
 *         with it — and created_at is whole seconds, so two messages in one
 *         second have no order at all.
 */
func (d *DB) AddMessage(sessionID, role, content string) (int64, error) {
	now := time.Now().Unix()
	res, err := d.conn.Exec(
		`INSERT INTO messages (session_id, role, content, created_at) VALUES (?, ?, ?, ?)`,
		sessionID, role, content, now,
	)
	if err != nil {
		return 0, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, err
	}
	if _, err := d.conn.Exec(`UPDATE sessions SET updated_at = ? WHERE id = ?`, now, sessionID); err != nil {
		// The message is written and has an id. A failed timestamp bump is worth
		// reporting but does not unwrite it, so the id goes back with the error.
		return id, err
	}
	return id, nil
}

// ReconcileDanglingTurns writes a terminal assistant reply to every session whose
// LAST message is a user turn. Such a turn means a run was killed mid-flight —
// almost always by a process restart or crash, which bypasses the execute
// handler's normal "store a terminal message even on disconnect" path. Without
// this, the UI heuristic "last message is a user turn ⇒ a run is still in flight"
// latches a progress bar FOREVER after a restart (no 'done' event ever arrives).
// Run once at startup; safe because at startup no run from a prior process can
// still be live. Returns how many turns it repaired.
func (d *DB) ReconcileDanglingTurns() (int, error) {
	const note = "_(This run was interrupted by a restart and produced no answer. Please re-send your message.)_"
	rows, err := d.conn.Query(`
		SELECT m.session_id FROM messages m
		WHERE m.id = (
			SELECT id FROM messages m2 WHERE m2.session_id = m.session_id
			ORDER BY created_at DESC, id DESC LIMIT 1
		) AND m.role = 'user'`)
	if err != nil {
		return 0, err
	}
	var sids []string
	for rows.Next() {
		var sid string
		if err := rows.Scan(&sid); err == nil {
			sids = append(sids, sid)
		}
	}
	rows.Close()
	n := 0
	for _, sid := range sids {
		if _, err := d.AddMessage(sid, "assistant", note); err == nil {
			n++
		}
	}
	return n, nil
}

/*
 * GetMessages returns all messages for a session in chronological order.
 * desc: Queries messages for a session ordered by created_at, defaulting to 1000 if limit is non-positive
 * param: sessionID - the session whose messages to retrieve
 * param: limit - maximum number of messages to return (defaults to 1000 if <= 0)
 * return: slice of Messages and nil error, or nil and an error on query failure
 */
func (d *DB) GetMessages(sessionID string, limit int) ([]Message, error) {
	if limit <= 0 {
		limit = 1000
	}
	rows, err := d.conn.Query(
		`SELECT id, session_id, role, content, dag_trace, created_at, compacted_into FROM messages
		 WHERE session_id = ? AND compacted_into = 0 ORDER BY created_at LIMIT ?`,
		sessionID, limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var msgs []Message
	for rows.Next() {
		var m Message
		if err := rows.Scan(&m.ID, &m.SessionID, &m.Role, &m.Content, &m.DAGTrace, &m.CreatedAt, &m.CompactedInto); err != nil {
			return nil, err
		}
		msgs = append(msgs, m)
	}
	return msgs, nil
}

// UpdateMessageContent overwrites one message's content, scoped to its session.
// The caller MUST have verified the session belongs to the requesting user
// (handlers do this via GetSessionForUser); the session_id clause is a second
// guard. Returns an error if no such message exists in that session.
func (d *DB) UpdateMessageContent(sessionID string, msgID int64, content string) error {
	res, err := d.conn.Exec(
		`UPDATE messages SET content = ? WHERE id = ? AND session_id = ?`,
		content, msgID, sessionID,
	)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("message not found in session")
	}
	return nil
}

// DeleteMessagesFrom removes the message with id == fromID and every later
// message in the session (by id). Used by regenerate (drop the last assistant
// reply) and edit-resubmit (drop from an edited user message onward). Scoped to
// the session; caller verifies ownership.
func (d *DB) DeleteMessagesFrom(sessionID string, fromID int64) error {
	_, err := d.conn.Exec(
		`DELETE FROM messages WHERE session_id = ? AND id >= ?`,
		sessionID, fromID,
	)
	return err
}

// GetRecentMessages returns the most recent `limit` messages for a session in
// chronological order (oldest → newest). GetMessages returns the OLDEST N
// (ORDER BY created_at LIMIT) — fine for the agent, but it drops the tail of a
// long conversation, which is exactly what a chat/RP thread needs. This keeps
// the tail instead.
//
// A limit of zero or less is every live message: the conversation is sent
// whole, so each turn's request starts with the one before it and a provider's
// prompt cache is read rather than written again.
func (d *DB) GetRecentMessages(sessionID string, limit int) ([]Message, error) {
	if limit <= 0 {
		limit = -1 // SQLite: no limit
	}
	rows, err := d.conn.Query(
		`SELECT id, session_id, role, content, dag_trace, created_at, compacted_into FROM messages
		 WHERE session_id = ? AND compacted_into = 0 ORDER BY created_at DESC LIMIT ?`,
		sessionID, limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var msgs []Message
	for rows.Next() {
		var m Message
		if err := rows.Scan(&m.ID, &m.SessionID, &m.Role, &m.Content, &m.DAGTrace, &m.CreatedAt, &m.CompactedInto); err != nil {
			return nil, err
		}
		msgs = append(msgs, m)
	}
	// Query returned newest-first; reverse to chronological.
	for i, j := 0, len(msgs)-1; i < j; i, j = i+1, j-1 {
		msgs[i], msgs[j] = msgs[j], msgs[i]
	}
	return msgs, nil
}

// ─── User-scoped methods (multi-tenant) ─────────────────────────────────────

/*
 * ListSessionsForUser returns sessions owned by a specific user.
 * desc: Queries sessions filtered by user_id, ordered by updated_at descending, defaulting to 50 if limit is non-positive
 * param: userID - the user whose sessions to retrieve
 * param: limit - maximum number of sessions to return (defaults to 50 if <= 0)
 * return: slice of Sessions and nil error, or nil and an error on query failure
 */
func (d *DB) ListSessionsForUser(userID string, limit int) ([]Session, error) {
	if limit <= 0 {
		limit = 50
	}
	rows, err := d.conn.Query(
		`SELECT id, channel, user_id, title, created_at, updated_at FROM sessions WHERE user_id = ? ORDER BY updated_at DESC LIMIT ?`,
		userID, limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var sessions []Session
	for rows.Next() {
		var s Session
		if err := rows.Scan(&s.ID, &s.Channel, &s.UserID, &s.Title, &s.CreatedAt, &s.UpdatedAt); err != nil {
			return nil, err
		}
		sessions = append(sessions, s)
	}
	return sessions, nil
}

/*
 * GetSessionForUser returns a session only if owned by the given user.
 * desc: Looks up a session by ID with an additional user_id filter for multi-tenant access control
 * param: id - the session ID to look up
 * param: userID - the user who must own the session
 * return: pointer to the Session and nil error, or nil and an error if not found or not owned by userID
 */
func (d *DB) GetSessionForUser(id, userID string) (*Session, error) {
	row := d.conn.QueryRow(
		`SELECT id, channel, user_id, title, created_at, updated_at FROM sessions WHERE id = ? AND user_id = ?`,
		id, userID,
	)
	var s Session
	if err := row.Scan(&s.ID, &s.Channel, &s.UserID, &s.Title, &s.CreatedAt, &s.UpdatedAt); err != nil {
		return nil, err
	}
	return &s, nil
}

/*
 * MessageCount returns the number of messages in a session.
 * desc: Counts all message rows belonging to the given session
 * param: sessionID - the session to count messages for
 * return: message count and nil error, or zero and an error on failure
 */
func (d *DB) MessageCount(sessionID string) (int, error) {
	var count int
	err := d.conn.QueryRow(`SELECT COUNT(*) FROM messages WHERE session_id = ?`, sessionID).Scan(&count)
	return count, err
}

/*
 * LiveMessageSize is how many messages of a session are still sent to a model,
 * and how many bytes they hold.
 * desc: Compacted messages are left out: a summary stands for them. Counting
 *       them too — as MessageCount does — kept a long conversation over the
 *       compaction threshold for good, so it was compacted again on every turn.
 * param: sessionID - the session to measure
 * return: the live message count, their total bytes, and any error
 */
func (d *DB) LiveMessageSize(sessionID string) (count, bytes int, err error) {
	err = d.conn.QueryRow(`SELECT COUNT(*), COALESCE(SUM(LENGTH(CAST(content AS BLOB))), 0)
		FROM messages WHERE session_id = ? AND compacted_into = 0`, sessionID).Scan(&count, &bytes)
	return count, bytes, err
}

/*
 * UpdateSessionTitle sets the session title.
 * desc: Updates the title column for the given session ID
 * param: id - the session ID to update
 * param: title - the new title string
 * return: error on query failure, nil on success
 */
func (d *DB) UpdateSessionTitle(id, title string) error {
	_, err := d.conn.Exec(`UPDATE sessions SET title = ? WHERE id = ?`, title, id)
	return err
}

/*
 * DeleteOldestMessages removes all but the keepNewest messages from a session.
 * desc: Deletes messages not in the most recent keepNewest set, used for context window compaction
 * param: sessionID - the session to trim
 * param: keepNewest - number of most recent messages to retain
 * return: error on query failure, nil on success
 */
/*
 * MarkCompacted records that the older messages of a session are now stood for
 * by a summary, without removing them.
 * desc: Everything but the newest keepNewest live messages is marked with
 *       summaryID. They stop being loaded for a model, and stay readable and
 *       searchable — before this they were deleted, so a conversation past the
 *       window was gone from the record and not only from the model's view, and
 *       whatever the summary left out could not be recovered by anyone.
 *       Already-compacted messages are left alone, so a second compaction does
 *       not reassign them to a later summary.
 * param: sessionID - the session being compacted
 * param: keepNewest - how many live messages remain live
 * param: summaryID - the message id of the summary that stands for the rest. It
 *       is excluded from the update: the summary is written with a timestamp
 *       older than the messages it precedes, so it would otherwise be among the
 *       oldest and be marked as standing for itself.
 * return: any error from the update
 */
func (d *DB) MarkCompacted(sessionID string, keepNewest int, summaryID int64) error {
	_, err := d.conn.Exec(
		`UPDATE messages SET compacted_into = ?
		  WHERE session_id = ? AND compacted_into = 0 AND id != ? AND id NOT IN (
			SELECT id FROM messages WHERE session_id = ? AND compacted_into = 0
			 ORDER BY created_at DESC LIMIT ?
		  )`, summaryID, sessionID, summaryID, sessionID, keepNewest,
	)
	return err
}

/*
 * GetFullTranscript returns a session's most recent messages, compacted ones
 * included.
 * desc: The reader for anyone showing the conversation rather than sending it to
 *       a model — each row carries compacted_into, so a summary can be shown in
 *       place with the messages it stands for. Returned oldest first, which is
 *       reading order.
 *
 *       The TAIL, not the head. `ORDER BY created_at LIMIT 200` returns the
 *       OLDEST 200, so a session that passed 200 messages served its opening and
 *       never its present: a 257-message conversation showed everything up to its
 *       200th message and nothing after, and since the 200th happened to be a
 *       question from the user, the view's "last message is a user message" test
 *       for a query in flight read it as one still running. Nothing was running
 *       and nothing was lost; the newest 57 messages were simply never asked for.
 *
 *       memory/manager.go carries this same correction for what a model is sent.
 *       It was found there and not here.
 *
 *       offset pages BACKWARDS from the end, so 0 is the most recent page and a
 *       larger offset reaches further back, which is the direction a reader
 *       scrolling up asks in.
 * param: sessionID - the session to read
 * param: limit - maximum rows (defaults to 200 when not positive)
 * param: offset - rows to skip, counting back from the newest
 * return: the messages, oldest first, or an error
 */
func (d *DB) GetFullTranscript(sessionID string, limit, offset int) ([]Message, error) {
	if limit <= 0 {
		limit = 200
	}
	if offset < 0 {
		offset = 0
	}
	// Taken newest-first so the limit cuts the old end, then turned back into
	// reading order below.
	rows, err := d.conn.Query(
		`SELECT id, session_id, role, content, dag_trace, created_at, compacted_into FROM messages
		  WHERE session_id = ? ORDER BY created_at DESC, id DESC LIMIT ? OFFSET ?`,
		sessionID, limit, offset,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var msgs []Message
	for rows.Next() {
		var m Message
		if err := rows.Scan(&m.ID, &m.SessionID, &m.Role, &m.Content, &m.DAGTrace, &m.CreatedAt, &m.CompactedInto); err != nil {
			return nil, err
		}
		msgs = append(msgs, m)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// Back into reading order. The query took the newest first so the limit would
	// cut the old end; a reader wants them the way they were written.
	for i, j := 0, len(msgs)-1; i < j; i, j = i+1, j-1 {
		msgs[i], msgs[j] = msgs[j], msgs[i]
	}
	return msgs, nil
}

// ErrNoSuchMessage is returned when a trace names a message that is not in the
// session it claims. Distinguishable so a caller can say the write went nowhere
// rather than logging a silent success.
var ErrNoSuchMessage = errors.New("no such message in this session")

/*
 * SetDAGTrace saves a DAG trace on the message it belongs to.
 * desc: The message is named, not looked up. It used to be "the newest
 *       assistant message in this session":
 *
 *         UPDATE ... WHERE id = (SELECT id ... ORDER BY created_at DESC LIMIT 1)
 *
 *       which is a different message as soon as anything else answers. Two
 *       writers race for that row — the run saves its own snapshot, and the
 *       browser posts the nodes it watched — so the last to arrive won and
 *       landed wherever the newest message happened to be. A one-node
 *       interjection replaced the trace of the run that had done the work, and
 *       created_at is whole seconds, so two messages in one second had no order
 *       to break the tie with.
 *
 *       sessionID stays as a guard rather than a lookup: an id belonging to
 *       another conversation matches nothing and is reported, instead of
 *       writing one session's trace onto another's message.
 * param: messageID - the message the trace was produced for.
 * param: sessionID - the session it must belong to.
 * param: trace - JSON string of the DAG execution trace.
 * return: ErrNoSuchMessage when the pair names no row; otherwise the query's error.
 */
func (d *DB) SetDAGTrace(messageID int64, sessionID, trace string) error {
	res, err := d.conn.Exec(
		`UPDATE messages SET dag_trace = ? WHERE id = ? AND session_id = ?`,
		trace, messageID, sessionID,
	)
	if err != nil {
		return err
	}
	// A write that matched nothing is the failure this function exists to make
	// visible: the trace has not been saved, and saying so is what stops it
	// being discovered later as an empty panel.
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrNoSuchMessage
	}
	return nil
}

/*
 * PrependMessage inserts a message with a specific timestamp (for compaction summaries).
 * desc: Inserts a message row with a caller-provided created_at timestamp instead of using the current time
 * param: sessionID - the session to add the message to
 * param: role - message role ("user", "assistant", or "system")
 * param: content - the message text content
 * param: createdAt - unix timestamp to set as the message creation time
 * return: error on insertion failure, nil on success
 */
func (d *DB) PrependMessage(sessionID, role, content string, createdAt int64) (int64, error) {
	res, err := d.conn.Exec(
		`INSERT INTO messages (session_id, role, content, created_at) VALUES (?, ?, ?, ?)`,
		sessionID, role, content, createdAt,
	)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// TaskRecord returns the session's task record as stored, "" when none.
func (d *DB) TaskRecord(sessionID string) (string, error) {
	var rec string
	err := d.conn.QueryRow(`SELECT task_record FROM sessions WHERE id = ?`, sessionID).Scan(&rec)
	return rec, err
}

// SetTaskRecord stores the session's task record.
func (d *DB) SetTaskRecord(sessionID, rec string) error {
	_, err := d.conn.Exec(`UPDATE sessions SET task_record = ? WHERE id = ?`, rec, sessionID)
	return err
}

// UserMessagesAfter returns the session's user messages with an id above
// afterID, oldest first, the newest limit of them (limit <= 0: all).
func (d *DB) UserMessagesAfter(sessionID string, afterID int64, limit int) ([]Message, error) {
	if limit <= 0 {
		limit = -1
	}
	rows, err := d.conn.Query(
		`SELECT id, content FROM messages WHERE session_id = ? AND role = 'user' AND id > ?
		 ORDER BY id DESC LIMIT ?`, sessionID, afterID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var msgs []Message
	for rows.Next() {
		m := Message{SessionID: sessionID, Role: "user"}
		if err := rows.Scan(&m.ID, &m.Content); err != nil {
			return nil, err
		}
		msgs = append(msgs, m)
	}
	for i, j := 0, len(msgs)-1; i < j; i, j = i+1, j-1 {
		msgs[i], msgs[j] = msgs[j], msgs[i]
	}
	return msgs, rows.Err()
}
