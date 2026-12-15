package main

import (
	"database/sql"
	"errors"
	"fmt"
	"log"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	_ "modernc.org/sqlite"
)

const currentSchemaVersion = 2

var debugPerfLog = os.Getenv("WATAURI_DEBUG_LOG") == "1"

type ChatQueryOptions struct {
	Limit               int
	Offset              int
	IncludeParticipants bool
	Archived            *bool
	Filter              string // "", "unread", "favorites", "groups"
	Search              string
}

type UserDataStore struct {
	db              *sql.DB
	mu              sync.RWMutex
	chatsVersion    int64
	contactsVersion int64
	chatRevisions   map[string]int64
	totalChatsPlus1 atomic.Int64 // 0 = invalid, n+1 = cached count n
	totalContPlus1  atomic.Int64 // 0 = invalid, n+1 = cached count n

	stmtsOnce sync.Once
	stmts     preparedStmts
}

type InsertMessageOptions struct {
	SkipUnreadIncrement bool
	SuppressSSE         bool
}

func escapeLike(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return r.Replace(s)
}

type preparedStmts struct {
	msgsLatest        *sql.Stmt
	msgsBefore        *sql.Stmt
	msgsAfterRev      *sql.Stmt
	msgsAfterTime     *sql.Stmt
	oldestUnread      *sql.Stmt
	msgsFromAnchor    *sql.Stmt
	chatParticipants  *sql.Stmt
	resolveContact    *sql.Stmt
	chatsDefaultPage  *sql.Stmt
	contactsDefaultPg *sql.Stmt
}

func (s *UserDataStore) initStmts() {
	s.stmtsOnce.Do(func() {
		s.stmts.msgsLatest, _ = s.db.Prepare(`SELECT id, sender_jid, text, timestamp, status, media_type, is_from_me, revision FROM messages WHERE chat_jid = ? ORDER BY timestamp_epoch DESC, id DESC LIMIT ?`)
		s.stmts.msgsBefore, _ = s.db.Prepare(`SELECT id, sender_jid, text, timestamp, status, media_type, is_from_me, revision FROM messages WHERE chat_jid = ? AND (timestamp_epoch < ? OR (timestamp_epoch = ? AND id < ?)) ORDER BY timestamp_epoch DESC, id DESC LIMIT ?`)
		s.stmts.msgsAfterRev, _ = s.db.Prepare(`SELECT id, sender_jid, text, timestamp, status, media_type, is_from_me, revision FROM messages WHERE chat_jid = ? AND revision > ? ORDER BY revision ASC LIMIT ?`)
		s.stmts.msgsAfterTime, _ = s.db.Prepare(`SELECT id, sender_jid, text, timestamp, status, media_type, is_from_me, revision FROM messages WHERE chat_jid = ? AND (timestamp_epoch > ? OR (timestamp_epoch = ? AND id > ?)) ORDER BY timestamp_epoch ASC, id ASC LIMIT ?`)
		s.stmts.oldestUnread, _ = s.db.Prepare(`SELECT id, timestamp_epoch FROM messages WHERE chat_jid = ? AND is_from_me = 0 AND status != 'read' ORDER BY timestamp_epoch ASC, id ASC LIMIT 1`)
		s.stmts.msgsFromAnchor, _ = s.db.Prepare(`SELECT id, sender_jid, text, timestamp, status, media_type, is_from_me, revision FROM messages WHERE chat_jid = ? AND (timestamp_epoch > ? OR (timestamp_epoch = ? AND id >= ?)) ORDER BY timestamp_epoch ASC, id ASC LIMIT ?`)
		s.stmts.chatParticipants, _ = s.db.Prepare(`SELECT
			p.user_jid,
			COALESCE(CASE WHEN p.user_jid LIKE '%@s.whatsapp.net' THEN p.user_jid END, lid_map.phone_jid) AS phone_jid,
			COALESCE(CASE WHEN p.user_jid LIKE '%@lid' THEN p.user_jid END, phone_map.lid_jid) AS lid_jid,
			COALESCE(NULLIF(c.name, ''), NULLIF(pc.name, ''), NULLIF(lc.name, '')) AS name,
			COALESCE(NULLIF(c.avatar, ''), NULLIF(pc.avatar, ''), NULLIF(lc.avatar, '')) AS avatar,
			COALESCE(NULLIF(c.push_name, ''), NULLIF(pc.push_name, ''), NULLIF(lc.push_name, '')) AS push_name,
			COALESCE(NULLIF(c.status, ''), NULLIF(pc.status, ''), NULLIF(lc.status, '')) AS status
		FROM chat_participants p
		LEFT JOIN contacts c ON c.jid = p.user_jid
		LEFT JOIN jid_mappings lid_map ON lid_map.lid_jid = p.user_jid
		LEFT JOIN contacts pc ON pc.jid = lid_map.phone_jid
		LEFT JOIN jid_mappings phone_map ON phone_map.phone_jid = p.user_jid
		LEFT JOIN contacts lc ON lc.jid = phone_map.lid_jid
		WHERE p.chat_jid = ?
		ORDER BY p.rank DESC,
			COALESCE(NULLIF(c.name, ''), NULLIF(pc.name, ''), NULLIF(lc.name, ''), NULLIF(c.push_name, ''), NULLIF(pc.push_name, ''), NULLIF(lc.push_name, ''), p.user_jid)`)
		s.stmts.resolveContact, _ = s.db.Prepare(`SELECT
			COALESCE(c.jid, pc.jid, lc.jid) AS found_jid,
			COALESCE(CASE WHEN ? LIKE '%@s.whatsapp.net' THEN ? END, lid_map.phone_jid) AS phone_jid,
			COALESCE(CASE WHEN ? LIKE '%@lid' THEN ? END, phone_map.lid_jid) AS lid_jid,
			COALESCE(NULLIF(c.name, ''), NULLIF(pc.name, ''), NULLIF(lc.name, '')) AS name,
			COALESCE(NULLIF(c.avatar, ''), NULLIF(pc.avatar, ''), NULLIF(lc.avatar, '')) AS avatar,
			COALESCE(NULLIF(c.push_name, ''), NULLIF(pc.push_name, ''), NULLIF(lc.push_name, '')) AS push_name,
			COALESCE(NULLIF(c.status, ''), NULLIF(pc.status, ''), NULLIF(lc.status, '')) AS status
		FROM (SELECT ? AS jid) q
		LEFT JOIN contacts c ON c.jid = q.jid
		LEFT JOIN jid_mappings lid_map ON lid_map.lid_jid = q.jid
		LEFT JOIN contacts pc ON pc.jid = lid_map.phone_jid
		LEFT JOIN jid_mappings phone_map ON phone_map.phone_jid = q.jid
		LEFT JOIN contacts lc ON lc.jid = phone_map.lid_jid`)
		s.stmts.chatsDefaultPage, _ = s.db.Prepare(`SELECT
			ch.jid,
			CASE WHEN ch.is_group = 0 THEN
				COALESCE(NULLIF(c.name, ''), NULLIF(pc.name, ''), NULLIF(lc.name, ''), NULLIF(c.push_name, ''), NULLIF(pc.push_name, ''), NULLIF(lc.push_name, ''), NULLIF(ch.name, ''))
			ELSE
				NULLIF(ch.name, '')
			END AS resolved_name,
			COALESCE(NULLIF(ch.avatar, ''), CASE WHEN ch.is_group = 0 THEN COALESCE(NULLIF(c.avatar, ''), NULLIF(pc.avatar, ''), NULLIF(lc.avatar, '')) END) AS resolved_avatar,
			ch.last_message_id, ch.last_message_text, ch.last_message_timestamp, ch.last_message_sender,
			CASE WHEN ch.is_group = 1 AND ch.last_message_sender IS NOT NULL AND ch.last_message_sender != '' THEN
				COALESCE(NULLIF(sc.name, ''), NULLIF(spc.name, ''), NULLIF(slc.name, ''), NULLIF(sc.push_name, ''), NULLIF(spc.push_name, ''), NULLIF(slc.push_name, ''))
			END AS last_sender_name,
			ch.unread_count, ch.is_group, ch.is_archived, ch.is_starred, ch.is_community,
			lm.is_from_me, lm.status, lm.media_type
		FROM chats ch
		LEFT JOIN contacts c ON ch.is_group = 0 AND c.jid = ch.jid
		LEFT JOIN jid_mappings lid_m ON ch.is_group = 0 AND lid_m.lid_jid = ch.jid
		LEFT JOIN contacts pc ON pc.jid = lid_m.phone_jid
		LEFT JOIN jid_mappings phone_m ON ch.is_group = 0 AND phone_m.phone_jid = ch.jid
		LEFT JOIN contacts lc ON lc.jid = phone_m.lid_jid
		LEFT JOIN contacts sc ON ch.is_group = 1 AND sc.jid = ch.last_message_sender
		LEFT JOIN jid_mappings slid_m ON ch.is_group = 1 AND slid_m.lid_jid = ch.last_message_sender
		LEFT JOIN contacts spc ON spc.jid = slid_m.phone_jid
		LEFT JOIN jid_mappings sphone_m ON ch.is_group = 1 AND sphone_m.phone_jid = ch.last_message_sender
		LEFT JOIN contacts slc ON slc.jid = sphone_m.lid_jid
		LEFT JOIN messages lm ON lm.id = ch.last_message_id
		ORDER BY ch.last_message_timestamp_epoch DESC, ch.jid DESC
		LIMIT ? OFFSET ?`)
		s.stmts.contactsDefaultPg, _ = s.db.Prepare(`SELECT jid, name, avatar, push_name, status, is_saved FROM contacts ORDER BY is_saved DESC, sort_name COLLATE NOCASE, jid LIMIT ? OFFSET ?`)
	})
}

func configureSQLite(db *sql.DB) {
	pragmas := []string{
		`PRAGMA journal_mode = WAL`,
		`PRAGMA synchronous = NORMAL`,
		`PRAGMA cache_size = -64000`,
		`PRAGMA temp_store = MEMORY`,
		`PRAGMA mmap_size = 268435456`,
		`PRAGMA busy_timeout = 5000`,
	}
	for _, p := range pragmas {
		_, _ = db.Exec(p)
	}
}

func newUserDataStore() (*UserDataStore, error) {
	log.Println("[store] Opening userdata.db with WAL journal mode")
	dsn := "file:userdata.db?_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_pragma=cache_size(-64000)&_pragma=temp_store(MEMORY)&_pragma=mmap_size(268435456)&_pragma=busy_timeout(5000)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		log.Printf("[store] Failed to open userdata.db: %v", err)
		return nil, err
	}
	s := &UserDataStore{
		db:              db,
		chatsVersion:    1,
		contactsVersion: 1,
		chatRevisions:   make(map[string]int64),
	}
	log.Println("[store] Running schema migration...")
	if err := s.migrate(); err != nil {
		log.Printf("[store] Migration failed: %v", err)
		return nil, err
	}
	s.initStmts()
	log.Println("[store] Schema migration complete")
	return s, nil
}

func (s *UserDataStore) ensureMapsLocked() {
	if s.chatRevisions == nil {
		s.chatRevisions = make(map[string]int64)
	}
	if s.chatsVersion == 0 {
		s.chatsVersion = 1
	}
	if s.contactsVersion == 0 {
		s.contactsVersion = 1
	}
}

func (s *UserDataStore) ChatsVersion() int64 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.chatsVersion == 0 {
		return 1
	}
	return s.chatsVersion
}

func (s *UserDataStore) ContactsVersion() int64 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.contactsVersion == 0 {
		return 1
	}
	return s.contactsVersion
}

func (s *UserDataStore) ChatRevision(chatJID string) (int64, error) {
	s.mu.RLock()
	if s.chatRevisions != nil {
		if rev, ok := s.chatRevisions[chatJID]; ok {
			s.mu.RUnlock()
			return rev, nil
		}
	}
	s.mu.RUnlock()

	s.mu.Lock()
	defer s.mu.Unlock()
	s.ensureMapsLocked()
	if rev, ok := s.chatRevisions[chatJID]; ok {
		return rev, nil
	}
	var latest int64
	if err := s.db.QueryRow(`SELECT COALESCE(MAX(revision), 0) FROM messages WHERE chat_jid = ?`, chatJID).Scan(&latest); err != nil {
		return 0, err
	}
	s.chatRevisions[chatJID] = latest
	return latest, nil
}

func (s *UserDataStore) migrate() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ensureMapsLocked()

	var version int
	if err := s.db.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil {
		return err
	}
	if version >= currentSchemaVersion {
		return nil
	}

	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	queries := []string{
		`CREATE TABLE IF NOT EXISTS chats (
			jid TEXT PRIMARY KEY,
			name TEXT,
			avatar TEXT,
			last_message_id TEXT,
			last_message_text TEXT,
			last_message_timestamp TEXT,
			last_message_timestamp_epoch INTEGER,
			last_message_sender TEXT,
			unread_count INTEGER DEFAULT 0,
			is_group INTEGER DEFAULT 0,
			is_archived INTEGER DEFAULT 0,
			is_starred INTEGER DEFAULT 0,
			is_community INTEGER DEFAULT 0,
			updated_at TEXT
		)`,
		`CREATE TABLE IF NOT EXISTS messages (
			id TEXT PRIMARY KEY,
			chat_jid TEXT NOT NULL,
			sender_jid TEXT NOT NULL,
			text TEXT,
			timestamp TEXT,
			timestamp_epoch INTEGER NOT NULL,
			status TEXT DEFAULT 'sent',
			media_type TEXT,
			is_from_me INTEGER DEFAULT 0,
			revision INTEGER NOT NULL,
			FOREIGN KEY (chat_jid) REFERENCES chats(jid)
		)`,
		`CREATE TABLE IF NOT EXISTS contacts (
			jid TEXT PRIMARY KEY,
			name TEXT,
			avatar TEXT,
			push_name TEXT,
			status TEXT,
			sort_name TEXT,
			is_saved INTEGER DEFAULT 0
		)`,
		`CREATE TABLE IF NOT EXISTS chat_participants (
			chat_jid TEXT NOT NULL,
			user_jid TEXT NOT NULL,
			rank INTEGER DEFAULT 0,
			updated_at TEXT,
			PRIMARY KEY (chat_jid, user_jid),
			FOREIGN KEY (chat_jid) REFERENCES chats(jid),
			FOREIGN KEY (user_jid) REFERENCES contacts(jid)
		)`,
		`CREATE TABLE IF NOT EXISTS jid_mappings (
			lid_jid TEXT PRIMARY KEY,
			phone_jid TEXT NOT NULL,
			updated_at TEXT
		)`,
		`CREATE VIRTUAL TABLE IF NOT EXISTS messages_fts USING fts5(
			text,
			content=messages,
			content_rowid=rowid
		)`,
	}
	for i, q := range queries {
		if _, err := tx.Exec(q); err != nil {
			log.Printf("[store] Migration step %d failed: %v\nQuery: %.100s", i, err, q)
			return err
		}
	}
	for _, trigger := range []string{"messages_ai", "messages_ad", "messages_au"} {
		if _, err := tx.Exec(`DROP TRIGGER IF EXISTS ` + trigger); err != nil {
			return err
		}
	}
	if err := addColumnIfMissing(tx, "chats", "last_message_timestamp_epoch", "INTEGER"); err != nil {
		return err
	}
	if err := addColumnIfMissing(tx, "messages", "timestamp_epoch", "INTEGER"); err != nil {
		return err
	}
	if err := addColumnIfMissing(tx, "messages", "revision", "INTEGER"); err != nil {
		return err
	}
	if err := addColumnIfMissing(tx, "contacts", "sort_name", "TEXT"); err != nil {
		return err
	}
	if err := addColumnIfMissing(tx, "contacts", "is_saved", "INTEGER DEFAULT 0"); err != nil {
		return err
	}
	if err := backfillEpochs(tx); err != nil {
		return err
	}
	for _, q := range []string{
		`UPDATE messages SET revision = rowid WHERE revision IS NULL OR revision = 0`,
		`UPDATE contacts SET sort_name = COALESCE(NULLIF(name, ''), NULLIF(push_name, ''), jid), is_saved = CASE WHEN name IS NOT NULL AND name != '' THEN 1 ELSE 0 END WHERE sort_name IS NULL OR sort_name = ''`,
		`CREATE TABLE IF NOT EXISTS message_revision (singleton INTEGER PRIMARY KEY CHECK (singleton = 1), revision INTEGER NOT NULL)`,
		`INSERT INTO message_revision (singleton, revision) SELECT 1, COALESCE(MAX(revision), 0) FROM messages WHERE true ON CONFLICT(singleton) DO UPDATE SET revision = MAX(message_revision.revision, excluded.revision)`,
		`CREATE INDEX IF NOT EXISTS chats_last_message_epoch_idx ON chats(last_message_timestamp_epoch DESC, jid DESC)`,
		`CREATE INDEX IF NOT EXISTS messages_chat_newest_idx ON messages(chat_jid, timestamp_epoch DESC, id DESC)`,
		`CREATE INDEX IF NOT EXISTS messages_chat_revision_idx ON messages(chat_jid, revision)`,
		`CREATE INDEX IF NOT EXISTS messages_chat_unread_idx ON messages(chat_jid, timestamp_epoch ASC, id ASC) WHERE is_from_me = 0 AND status != 'read'`,
		`CREATE INDEX IF NOT EXISTS chat_participants_user_idx ON chat_participants(user_jid)`,
		`CREATE UNIQUE INDEX IF NOT EXISTS jid_mappings_phone_jid_idx ON jid_mappings(phone_jid)`,
		`CREATE INDEX IF NOT EXISTS contacts_list_idx ON contacts(is_saved DESC, sort_name COLLATE NOCASE, jid)`,
		`INSERT INTO messages_fts(messages_fts) VALUES('rebuild')`,
		`CREATE TRIGGER messages_ai AFTER INSERT ON messages BEGIN
			INSERT INTO messages_fts(rowid, text) VALUES (new.rowid, new.text);
		END`,
		`CREATE TRIGGER messages_ad AFTER DELETE ON messages BEGIN
			INSERT INTO messages_fts(messages_fts, rowid, text) VALUES('delete', old.rowid, old.text);
		END`,
		`CREATE TRIGGER messages_au AFTER UPDATE ON messages BEGIN
			INSERT INTO messages_fts(messages_fts, rowid, text) VALUES('delete', old.rowid, old.text);
			INSERT INTO messages_fts(rowid, text) VALUES (new.rowid, new.text);
		END`,
		fmt.Sprintf(`PRAGMA user_version = %d`, currentSchemaVersion),
	} {
		if _, err := tx.Exec(q); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func addColumnIfMissing(tx *sql.Tx, table, column, definition string) error {
	rows, err := tx.Query(`PRAGMA table_info(` + table + `)`)
	if err != nil {
		return err
	}
	found := false
	for rows.Next() {
		var cid, notNull, primaryKey int
		var name, dataType string
		var defaultValue any
		if err := rows.Scan(&cid, &name, &dataType, &notNull, &defaultValue, &primaryKey); err != nil {
			rows.Close()
			return err
		}
		found = found || name == column
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if found {
		return nil
	}
	_, err = tx.Exec(`ALTER TABLE ` + table + ` ADD COLUMN ` + column + ` ` + definition)
	return err
}

func backfillEpochs(tx *sql.Tx) error {
	for _, table := range []struct {
		name, timestampColumn, epochColumn string
	}{
		{"messages", "timestamp", "timestamp_epoch"},
		{"chats", "last_message_timestamp", "last_message_timestamp_epoch"},
	} {
		rows, err := tx.Query(fmt.Sprintf(`SELECT rowid, %s FROM %s WHERE %s IS NULL AND %s IS NOT NULL AND %s != ''`, table.timestampColumn, table.name, table.epochColumn, table.timestampColumn, table.timestampColumn))
		if err != nil {
			return err
		}
		var updates [][2]int64
		for rows.Next() {
			var rowID int64
			var timestamp string
			if err := rows.Scan(&rowID, &timestamp); err != nil {
				rows.Close()
				return err
			}
			epoch, err := timestampEpoch(timestamp)
			if err != nil {
				rows.Close()
				return fmt.Errorf("migrate %s row %d timestamp: %w", table.name, rowID, err)
			}
			updates = append(updates, [2]int64{rowID, epoch})
		}
		if err := rows.Close(); err != nil {
			return err
		}
		for _, update := range updates {
			if _, err := tx.Exec(fmt.Sprintf(`UPDATE %s SET %s = ? WHERE rowid = ?`, table.name, table.epochColumn), update[1], update[0]); err != nil {
				return err
			}
		}
	}
	return nil
}

func timestampEpoch(timestamp string) (int64, error) {
	parsed, err := time.Parse(time.RFC3339Nano, timestamp)
	if err != nil {
		return 0, err
	}
	return parsed.UnixNano(), nil
}

func computeContactSortFields(c User) (string, int) {
	isSaved := 0
	sortName := c.ID
	if c.Name != "" {
		sortName = c.Name
		isSaved = 1
	} else if c.PushName != "" {
		sortName = c.PushName
	}
	return sortName, isSaved
}

func (s *UserDataStore) EnsureChatExists(jid string, isGroup bool) error {
	s.mu.Lock()
	s.ensureMapsLocked()

	res, err := s.db.Exec(
		`INSERT OR IGNORE INTO chats (jid, is_group, updated_at) VALUES (?, ?, ?)`,
		jid, boolToInt(isGroup), time.Now().Format(time.RFC3339),
	)
	if err != nil {
		s.mu.Unlock()
		return err
	}
	affected, _ := res.RowsAffected()
	if affected > 0 {
		s.chatsVersion++
		s.totalChatsPlus1.Store(0)
	}
	s.mu.Unlock()
	if affected > 0 {
		invalidateHTTPCache()
	}
	return nil
}

func (s *UserDataStore) UpsertChat(chat Chat) error {
	s.mu.Lock()
	s.ensureMapsLocked()

	start := time.Now()
	now := time.Now().Format(time.RFC3339)
	var lastMessageEpoch *int64
	if chat.LastMessageTimestamp != "" {
		epoch, err := timestampEpoch(chat.LastMessageTimestamp)
		if err != nil {
			s.mu.Unlock()
			return err
		}
		lastMessageEpoch = &epoch
	}
	_, err := s.db.Exec(
		`INSERT INTO chats (jid, name, avatar, last_message_id, last_message_text, last_message_timestamp, last_message_timestamp_epoch, last_message_sender, unread_count, is_group, is_archived, is_starred, is_community, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(jid) DO UPDATE SET
			name=COALESCE(NULLIF(EXCLUDED.name, ''), name),
			avatar=COALESCE(NULLIF(EXCLUDED.avatar, ''), avatar),
			last_message_id=COALESCE(NULLIF(EXCLUDED.last_message_id, ''), last_message_id),
			last_message_text=COALESCE(NULLIF(EXCLUDED.last_message_text, ''), last_message_text),
			last_message_timestamp=COALESCE(NULLIF(EXCLUDED.last_message_timestamp, ''), last_message_timestamp),
			last_message_timestamp_epoch=COALESCE(EXCLUDED.last_message_timestamp_epoch, last_message_timestamp_epoch),
			last_message_sender=COALESCE(NULLIF(EXCLUDED.last_message_sender, ''), last_message_sender),
			unread_count=EXCLUDED.unread_count,
			is_archived=EXCLUDED.is_archived,
			is_starred=EXCLUDED.is_starred,
			is_community=EXCLUDED.is_community,
			updated_at=EXCLUDED.updated_at`,
		chat.ID, chat.Name, chat.Avatar,
		chat.LastMessageID, chat.LastMessageText, chat.LastMessageTimestamp, lastMessageEpoch, chat.LastMessageSender,
		chat.UnreadCount, boolToInt(chat.IsGroup),
		boolToInt(chat.IsArchived), boolToInt(chat.IsStarred), boolToInt(chat.IsCommunity),
		now,
	)
	if err != nil {
		s.mu.Unlock()
		log.Printf("[store] UpsertChat(%s) error: %v (%v)", chat.ID, err, time.Since(start))
		return err
	}
	s.chatsVersion++
	s.totalChatsPlus1.Store(0)
	s.mu.Unlock()
	invalidateHTTPCache()
	return nil
}

func (s *UserDataStore) UpsertChatParticipant(chatJID, userJID string, rank int) error {
	s.mu.Lock()
	s.ensureMapsLocked()

	start := time.Now()
	_, err := s.db.Exec(
		`INSERT INTO chat_participants (chat_jid, user_jid, rank, updated_at)
		VALUES (?, ?, ?, ?)
		ON CONFLICT(chat_jid, user_jid) DO UPDATE SET
			rank = excluded.rank,
			updated_at = excluded.updated_at`,
		chatJID, userJID, rank, start.Format(time.RFC3339),
	)
	if err != nil {
		s.mu.Unlock()
		log.Printf("[store] UpsertChatParticipant(%s -> %s) error: %v (%v)", userJID, chatJID, err, time.Since(start))
		return err
	}
	s.chatsVersion++
	s.mu.Unlock()
	invalidateHTTPCache()
	if eventBus != nil {
		eventBus.Publish("chats_updated", map[string]string{"chatId": chatJID})
	}
	return nil
}

func (s *UserDataStore) DeleteChatParticipant(chatJID, userJID string) error {
	s.mu.Lock()
	s.ensureMapsLocked()
	start := time.Now()
	_, err := s.db.Exec(
		`DELETE FROM chat_participants WHERE chat_jid = ? AND user_jid = ?`,
		chatJID, userJID,
	)
	if err != nil {
		s.mu.Unlock()
		log.Printf("[store] DeleteChatParticipant(%s -> %s) error: %v (%v)", userJID, chatJID, err, time.Since(start))
		return err
	}
	s.chatsVersion++
	s.mu.Unlock()
	invalidateHTTPCache()
	if eventBus != nil {
		eventBus.Publish("chats_updated", map[string]string{"chatId": chatJID})
	}
	if debugPerfLog {
		log.Printf("[store] DeleteChatParticipant(%s -> %s) OK (%v)", userJID, chatJID, time.Since(start))
	}
	return nil
}

func (s *UserDataStore) ResolveContact(jid string) (User, bool, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.resolveContactLocked(jid)
}

func (s *UserDataStore) resolveContactLocked(jid string) (User, bool, error) {
	s.initStmts()
	var best User
	var name, avatar, pushName, status, phoneJID, lidJID sql.NullString
	var foundJID sql.NullString
	var row *sql.Row
	if s.stmts.resolveContact != nil {
		row = s.stmts.resolveContact.QueryRow(jid, jid, jid, jid, jid)
	} else {
		row = s.db.QueryRow(
			`SELECT
			COALESCE(c.jid, pc.jid, lc.jid) AS found_jid,
			COALESCE(CASE WHEN ? LIKE '%@s.whatsapp.net' THEN ? END, lid_map.phone_jid) AS phone_jid,
			COALESCE(CASE WHEN ? LIKE '%@lid' THEN ? END, phone_map.lid_jid) AS lid_jid,
			COALESCE(NULLIF(c.name, ''), NULLIF(pc.name, ''), NULLIF(lc.name, '')) AS name,
			COALESCE(NULLIF(c.avatar, ''), NULLIF(pc.avatar, ''), NULLIF(lc.avatar, '')) AS avatar,
			COALESCE(NULLIF(c.push_name, ''), NULLIF(pc.push_name, ''), NULLIF(lc.push_name, '')) AS push_name,
			COALESCE(NULLIF(c.status, ''), NULLIF(pc.status, ''), NULLIF(lc.status, '')) AS status
		FROM (SELECT ? AS jid) q
		LEFT JOIN contacts c ON c.jid = q.jid
		LEFT JOIN jid_mappings lid_map ON lid_map.lid_jid = q.jid
		LEFT JOIN contacts pc ON pc.jid = lid_map.phone_jid
		LEFT JOIN jid_mappings phone_map ON phone_map.phone_jid = q.jid
		LEFT JOIN contacts lc ON lc.jid = phone_map.lid_jid`,
			jid, jid, jid, jid, jid,
		)
	}
	err := row.Scan(&foundJID, &phoneJID, &lidJID, &name, &avatar, &pushName, &status)
	if err != nil {
		return User{}, false, err
	}
	if !foundJID.Valid {
		return User{}, false, nil
	}
	best.ID = jid
	if name.Valid {
		best.Name = name.String
		best.IsSaved = name.String != ""
	}
	if avatar.Valid {
		best.Avatar = avatar.String
	}
	if pushName.Valid {
		best.PushName = pushName.String
	}
	if status.Valid {
		best.Status = status.String
	}
	if phoneJID.Valid {
		best.PhoneJID = phoneJID.String
		best.PhoneNumber = phoneNumberFromJID(phoneJID.String)
	}
	if lidJID.Valid {
		best.LIDJID = lidJID.String
	}
	return best, true, nil
}

func contactScore(contact User) int {
	if contact.Name != "" {
		return 3
	}
	if contact.PushName != "" {
		return 2
	}
	return 1
}

func contactDisplayName(contact User, fallbackJID string) string {
	if contact.Name != "" {
		return contact.Name
	}
	if contact.PushName != "" {
		return contact.PushName
	}
	return displayNameFromJID(fallbackJID)
}

func displayNameFromJID(jid string) string {
	user, _, ok := strings.Cut(jid, "@")
	if ok && user != "" {
		return user
	}
	if jid != "" {
		return jid
	}
	return "Unknown chat"
}

func (s *UserDataStore) CanonicalDirectChatJID(jid string) (string, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.canonicalDirectChatJIDLocked(jid)
}

func (s *UserDataStore) canonicalDirectChatJIDLocked(jid string) (string, error) {
	if !strings.HasSuffix(jid, "@lid") {
		return jid, nil
	}

	var phoneJID string
	err := s.db.QueryRow(
		`SELECT phone_jid FROM jid_mappings WHERE lid_jid = ?`,
		jid,
	).Scan(&phoneJID)
	if err == sql.ErrNoRows {
		return jid, nil
	}
	if err != nil {
		return "", err
	}
	if phoneJID == "" {
		return jid, nil
	}
	return phoneJID, nil
}

func (s *UserDataStore) UpsertJIDMapping(lidJID, phoneJID string) error {
	s.mu.Lock()
	s.ensureMapsLocked()

	start := time.Now()
	tx, err := s.db.Begin()
	if err != nil {
		s.mu.Unlock()
		return err
	}
	defer tx.Rollback()

	if _, err := tx.Exec(`DELETE FROM jid_mappings WHERE lid_jid <> ? AND phone_jid = ?`, lidJID, phoneJID); err != nil {
		s.mu.Unlock()
		log.Printf("[store] UpsertJIDMapping(%s -> %s) delete error: %v (%v)", lidJID, phoneJID, err, time.Since(start))
		return err
	}
	if _, err := tx.Exec(
		`INSERT INTO jid_mappings (lid_jid, phone_jid, updated_at)
		VALUES (?, ?, ?)
		ON CONFLICT(lid_jid) DO UPDATE SET
			phone_jid = excluded.phone_jid,
			updated_at = excluded.updated_at`,
		lidJID, phoneJID, start.Format(time.RFC3339),
	); err != nil {
		s.mu.Unlock()
		log.Printf("[store] UpsertJIDMapping(%s -> %s) error: %v (%v)", lidJID, phoneJID, err, time.Since(start))
		return err
	}
	if err := tx.Commit(); err != nil {
		s.mu.Unlock()
		log.Printf("[store] UpsertJIDMapping(%s -> %s) commit error: %v (%v)", lidJID, phoneJID, err, time.Since(start))
		return err
	}

	s.chatsVersion++
	s.contactsVersion++
	s.mu.Unlock()
	invalidateHTTPCache()
	return nil
}

func (s *UserDataStore) UpsertContactsBatch(contacts []User) (int, error) {
	if len(contacts) == 0 {
		return 0, nil
	}
	s.mu.Lock()
	s.ensureMapsLocked()

	tx, err := s.db.Begin()
	if err != nil {
		s.mu.Unlock()
		return 0, err
	}
	defer tx.Rollback()

	stmt, err := tx.Prepare(`INSERT INTO contacts (jid, name, avatar, push_name, status, sort_name, is_saved)
		VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(jid) DO UPDATE SET
			name = COALESCE(NULLIF(EXCLUDED.name, ''), name),
			avatar = COALESCE(NULLIF(EXCLUDED.avatar, ''), avatar),
			push_name = COALESCE(NULLIF(EXCLUDED.push_name, ''), push_name),
			status = COALESCE(NULLIF(EXCLUDED.status, ''), status),
			sort_name = COALESCE(NULLIF(COALESCE(NULLIF(EXCLUDED.name, ''), name), ''), NULLIF(COALESCE(NULLIF(EXCLUDED.push_name, ''), push_name), ''), contacts.jid),
			is_saved = CASE WHEN COALESCE(NULLIF(EXCLUDED.name, ''), name) != '' THEN 1 ELSE 0 END`)
	if err != nil {
		s.mu.Unlock()
		return 0, err
	}
	defer stmt.Close()

	stored := 0
	for _, contact := range contacts {
		if contact.ID == "" {
			continue
		}
		sortName, isSaved := computeContactSortFields(contact)
		if _, err := stmt.Exec(contact.ID, contact.Name, contact.Avatar, contact.PushName, contact.Status, sortName, isSaved); err != nil {
			continue
		}
		stored++
	}
	if err := tx.Commit(); err != nil {
		s.mu.Unlock()
		return 0, err
	}
	s.contactsVersion++
	s.chatsVersion++
	s.totalContPlus1.Store(0)
	s.mu.Unlock()
	invalidateHTTPCache()
	if eventBus != nil {
		eventBus.Publish("contacts_updated", map[string]int{"stored": stored})
	}
	return stored, nil
}

func (s *UserDataStore) GetChats() ([]Chat, error) {
	page, err := s.GetChatsPage(ChatQueryOptions{})
	if err != nil {
		return nil, err
	}
	return page.Chats, nil
}

func (s *UserDataStore) GetChatsPage(opts ChatQueryOptions) (ChatsPage, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	start := time.Now()
	version := s.chatsVersion
	if version == 0 {
		version = 1
	}

	whereClauses := []string{}
	args := []any{}

	if opts.Archived != nil {
		whereClauses = append(whereClauses, "ch.is_archived = ?")
		args = append(args, boolToInt(*opts.Archived))
	}
	switch opts.Filter {
	case "unread":
		whereClauses = append(whereClauses, "ch.unread_count > 0")
	case "favorites":
		whereClauses = append(whereClauses, "ch.is_starred = 1")
	case "groups":
		whereClauses = append(whereClauses, "ch.is_group = 1")
	}

	searchTrim := strings.TrimSpace(opts.Search)
	hasWhere := len(whereClauses) > 0 || searchTrim != ""

	fromJoin := `FROM chats ch
		LEFT JOIN contacts c ON ch.is_group = 0 AND c.jid = ch.jid
		LEFT JOIN jid_mappings lid_m ON ch.is_group = 0 AND lid_m.lid_jid = ch.jid
		LEFT JOIN contacts pc ON pc.jid = lid_m.phone_jid
		LEFT JOIN jid_mappings phone_m ON ch.is_group = 0 AND phone_m.phone_jid = ch.jid
		LEFT JOIN contacts lc ON lc.jid = phone_m.lid_jid
		LEFT JOIN contacts sc ON ch.is_group = 1 AND sc.jid = ch.last_message_sender
		LEFT JOIN jid_mappings slid_m ON ch.is_group = 1 AND slid_m.lid_jid = ch.last_message_sender
		LEFT JOIN contacts spc ON spc.jid = slid_m.phone_jid
		LEFT JOIN jid_mappings sphone_m ON ch.is_group = 1 AND sphone_m.phone_jid = ch.last_message_sender
		LEFT JOIN contacts slc ON slc.jid = sphone_m.lid_jid
		LEFT JOIN messages lm ON lm.id = ch.last_message_id`

	if searchTrim != "" {
		like := "%" + escapeLike(searchTrim) + "%"
		whereClauses = append(whereClauses, `(
			ch.name LIKE ? ESCAPE '\' COLLATE NOCASE
			OR ch.jid LIKE ? ESCAPE '\' COLLATE NOCASE
			OR (ch.is_group = 0 AND (
				c.name LIKE ? ESCAPE '\' COLLATE NOCASE OR c.push_name LIKE ? ESCAPE '\' COLLATE NOCASE
				OR pc.name LIKE ? ESCAPE '\' COLLATE NOCASE OR pc.push_name LIKE ? ESCAPE '\' COLLATE NOCASE
				OR lc.name LIKE ? ESCAPE '\' COLLATE NOCASE OR lc.push_name LIKE ? ESCAPE '\' COLLATE NOCASE
			))
		)`)
		args = append(args, like, like, like, like, like, like, like, like)
	}

	whereSQL := ""
	if len(whereClauses) > 0 {
		whereSQL = " WHERE " + strings.Join(whereClauses, " AND ")
	}

	var rows *sql.Rows
	var err error
	if !hasWhere && opts.Limit > 0 {
		s.initStmts()
		if s.stmts.chatsDefaultPage != nil {
			rows, err = s.stmts.chatsDefaultPage.Query(opts.Limit+1, opts.Offset)
		}
	}
	if rows == nil && err == nil {
		// Single query for paginated or full list
		selectSQL := `SELECT
			ch.jid,
			CASE WHEN ch.is_group = 0 THEN
				COALESCE(
					NULLIF(c.name, ''), NULLIF(pc.name, ''), NULLIF(lc.name, ''),
					NULLIF(c.push_name, ''), NULLIF(pc.push_name, ''), NULLIF(lc.push_name, ''),
					NULLIF(ch.name, '')
				)
			ELSE
				NULLIF(ch.name, '')
			END AS resolved_name,
			COALESCE(
				NULLIF(ch.avatar, ''),
				CASE WHEN ch.is_group = 0 THEN COALESCE(NULLIF(c.avatar, ''), NULLIF(pc.avatar, ''), NULLIF(lc.avatar, '')) END
			) AS resolved_avatar,
			ch.last_message_id,
			ch.last_message_text,
			ch.last_message_timestamp,
			ch.last_message_sender,
			CASE WHEN ch.is_group = 1 AND ch.last_message_sender IS NOT NULL AND ch.last_message_sender != '' THEN
				COALESCE(
					NULLIF(sc.name, ''), NULLIF(spc.name, ''), NULLIF(slc.name, ''),
					NULLIF(sc.push_name, ''), NULLIF(spc.push_name, ''), NULLIF(slc.push_name, '')
				)
			END AS last_sender_name,
			ch.unread_count,
			ch.is_group,
			ch.is_archived,
			ch.is_starred,
			ch.is_community,
			lm.is_from_me,
			lm.status,
			lm.media_type
		` + fromJoin + whereSQL + ` ORDER BY ch.last_message_timestamp_epoch DESC, ch.jid DESC`

		queryArgs := append([]any{}, args...)
		if opts.Limit > 0 {
			selectSQL += ` LIMIT ? OFFSET ?`
			queryArgs = append(queryArgs, opts.Limit+1, opts.Offset)
		}

		rows, err = s.db.Query(selectSQL, queryArgs...)
	}
	if err != nil {
		log.Printf("[store] GetChatsPage query error: %v (%v)", err, time.Since(start))
		return ChatsPage{}, err
	}
	defer rows.Close()

	capHint := opts.Limit
	if capHint <= 0 {
		capHint = 64
	}
	chats := make([]Chat, 0, capHint)
	var groupIDs []string

	for rows.Next() {
		var c Chat
		var name, avatar sql.NullString
		var lastMsgID, lastMsgText, lastMsgTS, lastMsgSender, lastSenderName sql.NullString
		var isGroup, isArchived, isStarred, isCommunity int
		var lmFromMe sql.NullInt64
		var lmStatus, lmMediaType sql.NullString

		if err := rows.Scan(
			&c.ID, &name, &avatar,
			&lastMsgID, &lastMsgText, &lastMsgTS, &lastMsgSender, &lastSenderName,
			&c.UnreadCount, &isGroup, &isArchived, &isStarred, &isCommunity,
			&lmFromMe, &lmStatus, &lmMediaType,
		); err != nil {
			log.Printf("[store] GetChatsPage row scan error: %v (%v)", err, time.Since(start))
			return ChatsPage{}, err
		}

		c.IsGroup = intToBool(isGroup)
		if name.Valid && name.String != "" {
			n := name.String
			c.Name = &n
		} else if !c.IsGroup {
			n := displayNameFromJID(c.ID)
			c.Name = &n
		}
		if avatar.Valid && avatar.String != "" {
			a := avatar.String
			c.Avatar = &a
		}
		if lastMsgID.Valid && lastMsgID.String != "" {
			status := lmStatus.String
			if status == "" {
				if lmFromMe.Valid && lmFromMe.Int64 == 1 {
					status = "sent"
				} else {
					status = "received"
				}
			}
			msg := &Message{
				ID:         lastMsgID.String,
				Text:       lastMsgText.String,
				Timestamp:  lastMsgTS.String,
				SenderID:   lastMsgSender.String,
				SenderName: lastSenderName.String,
				Status:     status,
				MediaType:  lmMediaType.String,
				IsFromMe:   lmFromMe.Valid && lmFromMe.Int64 == 1,
			}
			c.LastMessage = msg
		}

		c.IsArchived = intToBool(isArchived)
		c.IsStarred = intToBool(isStarred)
		c.IsCommunity = intToBool(isCommunity)
		c.CanSend = true
		c.IsFavorite = c.IsStarred

		if c.IsGroup && opts.IncludeParticipants {
			groupIDs = append(groupIDs, c.ID)
		}
		chats = append(chats, c)
	}
	if err := rows.Err(); err != nil {
		return ChatsPage{}, err
	}

	hasMore := false
	if opts.Limit > 0 && len(chats) > opts.Limit {
		hasMore = true
		chats = chats[:opts.Limit]
		if len(groupIDs) > 0 && opts.IncludeParticipants {
			groupIDs = groupIDs[:0]
			for _, c := range chats {
				if c.IsGroup {
					groupIDs = append(groupIDs, c.ID)
				}
			}
		}
	}

	if opts.IncludeParticipants && len(groupIDs) > 0 {
		byChat, err := s.getChatParticipantsBatchLocked(groupIDs)
		if err != nil {
			log.Printf("[store] batch participants error: %v", err)
		} else {
			for i := range chats {
				if chats[i].IsGroup {
					if parts, ok := byChat[chats[i].ID]; ok {
						chats[i].Participants = parts
					} else {
						chats[i].Participants = []User{}
					}
				}
			}
		}
	}

	total := len(chats)
	if opts.Limit > 0 {
		if !hasWhere {
			if cached := s.totalChatsPlus1.Load(); cached > 0 {
				total = int(cached - 1)
			} else if err := s.db.QueryRow(`SELECT COUNT(*) FROM chats`).Scan(&total); err == nil {
				s.totalChatsPlus1.Store(int64(total) + 1)
			}
		} else if hasMore {
			total = opts.Offset + len(chats) + 1
		} else {
			total = opts.Offset + len(chats)
		}
	}

	var nextOffset *int
	if hasMore {
		next := opts.Offset + len(chats)
		nextOffset = &next
	}

	if debugPerfLog {
		log.Printf("[store] GetChatsPage -> %d chats (hasMore=%v, %v)", len(chats), hasMore, time.Since(start))
	}
	return ChatsPage{
		Chats:      chats,
		Total:      total,
		HasMore:    hasMore,
		NextOffset: nextOffset,
		Revision:   version,
	}, nil
}

func (s *UserDataStore) GetChatDetails(chatJID string) (ChatDetails, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	var isGroup int
	err := s.db.QueryRow(`SELECT is_group FROM chats WHERE jid = ?`, chatJID).Scan(&isGroup)
	if errors.Is(err, sql.ErrNoRows) {
		isGroup = boolToInt(strings.HasSuffix(chatJID, "@g.us"))
	} else if err != nil {
		return ChatDetails{}, err
	}

	if intToBool(isGroup) {
		participants, err := s.getChatParticipantsLocked(chatJID)
		if err != nil {
			return ChatDetails{}, err
		}
		return ChatDetails{
			ChatID:       chatJID,
			IsGroup:      true,
			Participants: participants,
		}, nil
	}

	contact, ok, err := s.resolveContactLocked(chatJID)
	if err != nil {
		return ChatDetails{}, err
	}
	if !ok {
		contact = User{
			ID:          chatJID,
			Name:        displayNameFromJID(chatJID),
			PhoneNumber: phoneNumberFromJID(chatJID),
		}
	} else if contact.Name == "" {
		if contact.PushName != "" {
			contact.Name = contact.PushName
		} else if contact.PhoneNumber != "" {
			contact.Name = contact.PhoneNumber
		} else {
			contact.Name = displayNameFromJID(chatJID)
		}
	}
	return ChatDetails{
		ChatID:  chatJID,
		IsGroup: false,
		Contact: &contact,
	}, nil
}

func (s *UserDataStore) GetCommonGroups(chatJID string) ([]Chat, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	candidates := []string{chatJID}
	if strings.HasSuffix(chatJID, "@s.whatsapp.net") {
		var lid string
		if err := s.db.QueryRow(`SELECT lid_jid FROM jid_mappings WHERE phone_jid = ?`, chatJID).Scan(&lid); err == nil && lid != "" {
			candidates = append(candidates, lid)
		}
	} else if strings.HasSuffix(chatJID, "@lid") {
		var phone string
		if err := s.db.QueryRow(`SELECT phone_jid FROM jid_mappings WHERE lid_jid = ?`, chatJID).Scan(&phone); err == nil && phone != "" {
			candidates = append(candidates, phone)
		}
	}

	placeholders := strings.TrimRight(strings.Repeat("?,", len(candidates)), ",")
	args := make([]any, len(candidates))
	for i, c := range candidates {
		args[i] = c
	}

	rows, err := s.db.Query(
		`SELECT DISTINCT c.jid, c.name, c.avatar, c.last_message_id, c.last_message_text, c.last_message_timestamp, c.unread_count, c.is_archived, c.is_starred, c.is_community, c.last_message_timestamp_epoch
		FROM chat_participants p
		JOIN chats c ON c.jid = p.chat_jid
		WHERE c.is_group = 1 AND p.user_jid IN (`+placeholders+`)
		ORDER BY c.last_message_timestamp_epoch DESC, c.jid DESC`,
		args...,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	groups := []Chat{}
	for rows.Next() {
		var c Chat
		var name, avatar, lmID, lmText, lmTS sql.NullString
		var isArchived, isStarred, isCommunity int
		var lmEpoch sql.NullInt64
		if err := rows.Scan(&c.ID, &name, &avatar, &lmID, &lmText, &lmTS, &c.UnreadCount, &isArchived, &isStarred, &isCommunity, &lmEpoch); err != nil {
			return nil, err
		}
		c.IsGroup = true
		c.CanSend = true
		if name.Valid && name.String != "" {
			n := name.String
			c.Name = &n
		}
		if avatar.Valid && avatar.String != "" {
			a := avatar.String
			c.Avatar = &a
		}
		if lmID.Valid && lmID.String != "" {
			c.LastMessage = &Message{
				ID:        lmID.String,
				Text:      lmText.String,
				Timestamp: lmTS.String,
			}
		}
		c.IsArchived = intToBool(isArchived)
		c.IsStarred = intToBool(isStarred)
		c.IsCommunity = intToBool(isCommunity)
		groups = append(groups, c)
	}
	return groups, rows.Err()
}

func (s *UserDataStore) getChatParticipantsBatchLocked(chatJIDs []string) (map[string][]User, error) {
	if len(chatJIDs) == 0 {
		return map[string][]User{}, nil
	}
	placeholders := strings.TrimRight(strings.Repeat("?,", len(chatJIDs)), ",")
	args := make([]any, len(chatJIDs))
	for i, id := range chatJIDs {
		args[i] = id
	}
	rows, err := s.db.Query(
		`SELECT
			p.chat_jid,
			p.user_jid,
			COALESCE(
				CASE WHEN p.user_jid LIKE '%@s.whatsapp.net' THEN p.user_jid END,
				lid_map.phone_jid
			) AS phone_jid,
			COALESCE(
				CASE WHEN p.user_jid LIKE '%@lid' THEN p.user_jid END,
				phone_map.lid_jid
			) AS lid_jid,
			COALESCE(NULLIF(c.name, ''), NULLIF(pc.name, ''), NULLIF(lc.name, '')) AS name,
			COALESCE(NULLIF(c.avatar, ''), NULLIF(pc.avatar, ''), NULLIF(lc.avatar, '')) AS avatar,
			COALESCE(NULLIF(c.push_name, ''), NULLIF(pc.push_name, ''), NULLIF(lc.push_name, '')) AS push_name,
			COALESCE(NULLIF(c.status, ''), NULLIF(pc.status, ''), NULLIF(lc.status, '')) AS status
		FROM chat_participants p
		LEFT JOIN contacts c ON c.jid = p.user_jid
		LEFT JOIN jid_mappings lid_map ON lid_map.lid_jid = p.user_jid
		LEFT JOIN contacts pc ON pc.jid = lid_map.phone_jid
		LEFT JOIN jid_mappings phone_map ON phone_map.phone_jid = p.user_jid
		LEFT JOIN contacts lc ON lc.jid = phone_map.lid_jid
		WHERE p.chat_jid IN (`+placeholders+`)
		ORDER BY p.chat_jid, p.rank DESC,
			COALESCE(
				NULLIF(c.name, ''), NULLIF(pc.name, ''), NULLIF(lc.name, ''),
				NULLIF(c.push_name, ''), NULLIF(pc.push_name, ''), NULLIF(lc.push_name, ''),
				p.user_jid
			)`,
		args...,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	result := make(map[string][]User, len(chatJIDs))
	for rows.Next() {
		var chatJID string
		var participant User
		var name, avatar, pushName, status, phoneJID, lidJID sql.NullString
		if err := rows.Scan(&chatJID, &participant.ID, &phoneJID, &lidJID, &name, &avatar, &pushName, &status); err != nil {
			return nil, err
		}
		fillParticipant(&participant, name, avatar, pushName, status, phoneJID, lidJID)
		result[chatJID] = append(result[chatJID], participant)
	}
	return result, rows.Err()
}

func fillParticipant(participant *User, name, avatar, pushName, status, phoneJID, lidJID sql.NullString) {
	if name.Valid && name.String != "" {
		participant.Name = name.String
		participant.IsSaved = true
	}
	if avatar.Valid {
		participant.Avatar = avatar.String
	}
	if pushName.Valid {
		participant.PushName = pushName.String
	}
	if status.Valid {
		participant.Status = status.String
	}
	if phoneJID.Valid {
		participant.PhoneJID = phoneJID.String
		participant.PhoneNumber = phoneNumberFromJID(phoneJID.String)
	}
	if participant.Name == "" {
		if participant.PushName != "" {
			participant.Name = participant.PushName
		} else if participant.PhoneNumber != "" {
			participant.Name = participant.PhoneNumber
		} else {
			participant.Name = displayNameFromJID(participant.ID)
		}
	}
	if lidJID.Valid {
		participant.LIDJID = lidJID.String
	}
}

func (s *UserDataStore) getChatParticipantsLocked(chatJID string) ([]User, error) {
	s.initStmts()
	var rows *sql.Rows
	var err error
	if s.stmts.chatParticipants != nil {
		rows, err = s.stmts.chatParticipants.Query(chatJID)
	} else {
		rows, err = s.db.Query(
			`SELECT
			p.user_jid,
			COALESCE(
				CASE WHEN p.user_jid LIKE '%@s.whatsapp.net' THEN p.user_jid END,
				lid_map.phone_jid
			) AS phone_jid,
			COALESCE(
				CASE WHEN p.user_jid LIKE '%@lid' THEN p.user_jid END,
				phone_map.lid_jid
			) AS lid_jid,
			COALESCE(NULLIF(c.name, ''), NULLIF(pc.name, ''), NULLIF(lc.name, '')) AS name,
			COALESCE(NULLIF(c.avatar, ''), NULLIF(pc.avatar, ''), NULLIF(lc.avatar, '')) AS avatar,
			COALESCE(NULLIF(c.push_name, ''), NULLIF(pc.push_name, ''), NULLIF(lc.push_name, '')) AS push_name,
			COALESCE(NULLIF(c.status, ''), NULLIF(pc.status, ''), NULLIF(lc.status, '')) AS status
		FROM chat_participants p
		LEFT JOIN contacts c ON c.jid = p.user_jid
		LEFT JOIN jid_mappings lid_map ON lid_map.lid_jid = p.user_jid
		LEFT JOIN contacts pc ON pc.jid = lid_map.phone_jid
		LEFT JOIN jid_mappings phone_map ON phone_map.phone_jid = p.user_jid
		LEFT JOIN contacts lc ON lc.jid = phone_map.lid_jid
		WHERE p.chat_jid = ?
		ORDER BY p.rank DESC,
			COALESCE(
				NULLIF(c.name, ''),
				NULLIF(pc.name, ''),
				NULLIF(lc.name, ''),
				NULLIF(c.push_name, ''),
				NULLIF(pc.push_name, ''),
				NULLIF(lc.push_name, ''),
				p.user_jid
			)`,
			chatJID)
	}

	if err != nil {
		return nil, err
	}
	defer rows.Close()

	participants := []User{}
	for rows.Next() {
		var participant User
		var name, avatar, pushName, status, phoneJID, lidJID sql.NullString
		if err := rows.Scan(
			&participant.ID,
			&phoneJID,
			&lidJID,
			&name,
			&avatar,
			&pushName,
			&status,
		); err != nil {
			return nil, err
		}
		fillParticipant(&participant, name, avatar, pushName, status, phoneJID, lidJID)
		participants = append(participants, participant)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return participants, nil
}

func phoneNumberFromJID(jid string) string {
	user, server, ok := strings.Cut(jid, "@")
	if ok && server == "s.whatsapp.net" && user != "" {
		return user
	}
	return ""
}

func (s *UserDataStore) InsertMessage(msg Message) error {
	return s.InsertMessageWithOptions(msg, InsertMessageOptions{})
}

func (s *UserDataStore) InsertMessageWithOptions(msg Message, opts InsertMessageOptions) error {
	s.mu.Lock()
	s.ensureMapsLocked()

	start := time.Now()
	epoch, err := timestampEpoch(msg.Timestamp)
	if err != nil {
		s.mu.Unlock()
		return err
	}
	tx, err := s.db.Begin()
	if err != nil {
		s.mu.Unlock()
		return err
	}

	result, err := tx.Exec(
		`INSERT OR IGNORE INTO messages (id, chat_jid, sender_jid, text, timestamp, timestamp_epoch, status, media_type, is_from_me, revision) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, 0)`,
		msg.ID, msg.ChatJID, msg.SenderID, msg.Text, msg.Timestamp, epoch, msg.Status, msg.MediaType, boolToInt(msg.IsFromMe),
	)
	if err != nil {
		tx.Rollback()
		s.mu.Unlock()
		log.Printf("[store] InsertMessage(%s) error: %v (%v)", msg.ID, err, time.Since(start))
		return err
	}

	rows, err := result.RowsAffected()
	if err != nil {
		tx.Rollback()
		s.mu.Unlock()
		return err
	}
	var newRev int64
	var chatUnread int
	if rows > 0 {
		revision, err := nextMessageRevision(tx)
		if err != nil {
			tx.Rollback()
			s.mu.Unlock()
			return err
		}
		newRev = revision
		if _, err := tx.Exec(`UPDATE messages SET revision = ? WHERE id = ?`, revision, msg.ID); err != nil {
			tx.Rollback()
			s.mu.Unlock()
			return err
		}
		unreadIncrement := 0
		if !msg.IsFromMe && !opts.SkipUnreadIncrement {
			unreadIncrement = 1
		}
		_, err = tx.Exec(`
    INSERT INTO chats (
        jid,
        last_message_id,
        last_message_text,
        last_message_timestamp,
		last_message_timestamp_epoch,
        last_message_sender,
        unread_count,
        is_group,
        updated_at
    )
	    VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
    ON CONFLICT(jid) DO UPDATE SET
        last_message_id = CASE
	            WHEN chats.last_message_timestamp_epoch IS NULL
	                OR excluded.last_message_timestamp_epoch >= chats.last_message_timestamp_epoch
            THEN excluded.last_message_id
            ELSE chats.last_message_id
        END,
        last_message_text = CASE
	            WHEN chats.last_message_timestamp_epoch IS NULL
	                OR excluded.last_message_timestamp_epoch >= chats.last_message_timestamp_epoch
            THEN excluded.last_message_text
            ELSE chats.last_message_text
        END,
        last_message_timestamp = CASE
	            WHEN chats.last_message_timestamp_epoch IS NULL
	                OR excluded.last_message_timestamp_epoch >= chats.last_message_timestamp_epoch
            THEN excluded.last_message_timestamp
	            ELSE chats.last_message_timestamp
	        END,
		last_message_timestamp_epoch = MAX(COALESCE(chats.last_message_timestamp_epoch, excluded.last_message_timestamp_epoch), excluded.last_message_timestamp_epoch),
	        last_message_sender = CASE
	            WHEN chats.last_message_timestamp_epoch IS NULL
	                OR excluded.last_message_timestamp_epoch >= chats.last_message_timestamp_epoch
            THEN excluded.last_message_sender
            ELSE chats.last_message_sender
        END,
        unread_count = chats.unread_count + excluded.unread_count,
        is_group = excluded.is_group,
        updated_at = CASE
	            WHEN chats.last_message_timestamp_epoch IS NULL
	                OR excluded.last_message_timestamp_epoch >= chats.last_message_timestamp_epoch
            THEN excluded.updated_at
            ELSE chats.updated_at
        END
		`,
			msg.ChatJID,
			msg.ID,
			msg.Text,
			msg.Timestamp,
			epoch,
			msg.SenderID,
			unreadIncrement,
			boolToInt(strings.HasSuffix(msg.ChatJID, "@g.us")),
			time.Now().Format(time.RFC3339),
		)
		if err != nil {
			tx.Rollback()
			s.mu.Unlock()
			return err
		}
		if !opts.SuppressSSE {
			_ = tx.QueryRow(`SELECT unread_count FROM chats WHERE jid = ?`, msg.ChatJID).Scan(&chatUnread)
		}
	}

	if err := tx.Commit(); err != nil {
		s.mu.Unlock()
		return err
	}

	needSSE := rows > 0 && !opts.SuppressSSE && eventBus != nil && eventBus.SubscriberCount() > 0
	if rows > 0 {
		s.chatRevisions[msg.ChatJID] = newRev
		s.chatsVersion++
		s.totalChatsPlus1.Store(0)
	}
	if needSSE && strings.HasSuffix(msg.ChatJID, "@g.us") && !msg.IsFromMe && msg.SenderName == "" {
		if contact, ok, err := s.resolveContactLocked(msg.SenderID); err == nil && ok {
			msg.SenderName = contactDisplayName(contact, msg.SenderID)
		}
	}
	s.mu.Unlock()

	if rows > 0 {
		invalidateHTTPCache()
		if needSSE {
			msg.Revision = newRev
			eventBus.Publish("message", map[string]any{
				"chatId":       msg.ChatJID,
				"message":      msg,
				"unreadCount":  chatUnread,
				"latestCursor": latestRevisionCursor(newRev),
			})
		}
	}
	return nil
}

func (s *UserDataStore) DeleteMessage(messageID, chatJID string) error {
	s.mu.Lock()
	s.ensureMapsLocked()

	tx, err := s.db.Begin()
	if err != nil {
		s.mu.Unlock()
		return err
	}
	defer tx.Rollback()

	if _, err := tx.Exec(`DELETE FROM messages WHERE id = ?`, messageID); err != nil {
		s.mu.Unlock()
		return err
	}
	// Recompute chat's last_message_* if we just deleted the latest message
	var prevID, prevText, prevTS, prevSender string
	var prevEpoch int64
	err = tx.QueryRow(
		`SELECT id, text, timestamp, timestamp_epoch, sender_jid FROM messages WHERE chat_jid = ? ORDER BY timestamp_epoch DESC, id DESC LIMIT 1`,
		chatJID,
	).Scan(&prevID, &prevText, &prevTS, &prevEpoch, &prevSender)
	if errors.Is(err, sql.ErrNoRows) {
		_, _ = tx.Exec(`UPDATE chats SET last_message_id = NULL, last_message_text = NULL, last_message_timestamp = NULL, last_message_timestamp_epoch = NULL, last_message_sender = NULL WHERE jid = ? AND last_message_id = ?`, chatJID, messageID)
	} else if err == nil {
		_, _ = tx.Exec(`UPDATE chats SET last_message_id = ?, last_message_text = ?, last_message_timestamp = ?, last_message_timestamp_epoch = ?, last_message_sender = ? WHERE jid = ? AND last_message_id = ?`, prevID, prevText, prevTS, prevEpoch, prevSender, chatJID, messageID)
	}

	if err := tx.Commit(); err != nil {
		s.mu.Unlock()
		return err
	}
	s.chatsVersion++
	delete(s.chatRevisions, chatJID)
	s.mu.Unlock()
	invalidateHTTPCache()
	return nil
}

func (s *UserDataStore) GetUnreadInboundMessages(chatJID string, messageIDs []string) ([]Message, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	start := time.Now()
	var rows *sql.Rows
	var err error
	if len(messageIDs) == 0 {
		rows, err = s.db.Query(`SELECT id, sender_jid, timestamp FROM messages WHERE chat_jid = ? AND is_from_me = 0 AND status != 'read' ORDER BY timestamp_epoch ASC, id ASC`, chatJID)
	} else {
		placeholders := strings.TrimRight(strings.Repeat("?,", len(messageIDs)), ",")
		args := []any{chatJID}
		for _, id := range messageIDs {
			args = append(args, id)
		}
		rows, err = s.db.Query(`SELECT id, sender_jid, timestamp FROM messages WHERE chat_jid = ? AND id IN (`+placeholders+`) AND is_from_me = 0 AND status != 'read' ORDER BY timestamp_epoch ASC, id ASC`, args...)
	}
	if err != nil {
		log.Printf("[store] GetUnreadInboundMessages(%s) query error: %v (%v)", chatJID, err, time.Since(start))
		return nil, err
	}
	defer rows.Close()

	var messages []Message
	for rows.Next() {
		var message Message
		message.ChatJID = chatJID
		if err := rows.Scan(&message.ID, &message.SenderID, &message.Timestamp); err != nil {
			log.Printf("[store] GetUnreadInboundMessages(%s) row scan error: %v (%v)", chatJID, err, time.Since(start))
			return nil, err
		}
		messages = append(messages, message)
	}
	if err := rows.Err(); err != nil {
		log.Printf("[store] GetUnreadInboundMessages(%s) rows error: %v (%v)", chatJID, err, time.Since(start))
		return nil, err
	}

	if debugPerfLog {
		log.Printf("[store] GetUnreadInboundMessages(%s) -> %d messages (%v)", chatJID, len(messages), time.Since(start))
	}
	return messages, nil
}

func (s *UserDataStore) MarkChatRead(chatJID string, messageIDs []string) (int, error) {
	s.mu.Lock()
	s.ensureMapsLocked()

	start := time.Now()
	if len(messageIDs) == 0 {
		var unreadCount int
		err := s.db.QueryRow(`SELECT unread_count FROM chats WHERE jid = ?`, chatJID).Scan(&unreadCount)
		s.mu.Unlock()
		return unreadCount, err
	}

	tx, err := s.db.Begin()
	if err != nil {
		s.mu.Unlock()
		log.Printf("[store] MarkChatRead begin tx error : %v (%v) ", err, time.Since(start))
		return 0, err
	}
	stmt, err := tx.Prepare(`UPDATE messages SET status = 'read', revision = ? WHERE chat_jid = ? AND id = ? AND is_from_me = 0 AND status != 'read'`)
	if err != nil {
		tx.Rollback()
		s.mu.Unlock()
		log.Printf("[store] MarkChatRead(%s) preparer errorr: %v (%v)", chatJID, err, time.Since(start))
		return 0, err
	}
	defer stmt.Close()

	updatedCount := int64(0)
	var lastRev int64
	for _, id := range messageIDs {
		revision, err := nextMessageRevision(tx)
		if err != nil {
			tx.Rollback()
			s.mu.Unlock()
			return 0, err
		}
		result, err := stmt.Exec(revision, chatJID, id)
		if err != nil {
			tx.Rollback()
			s.mu.Unlock()
			log.Printf("[store] MarkChatRead(%s) update message %s error : %v (%v) ", chatJID, id, err, time.Since(start))
			return 0, err
		}
		rowsAffected, err := result.RowsAffected()
		if err != nil {
			tx.Rollback()
			s.mu.Unlock()
			log.Printf("[store] MarkChatRead(%s) rows affected for message %s error : %v (%v) ", chatJID, id, err, time.Since(start))
			return 0, err
		}
		if rowsAffected > 0 {
			lastRev = revision
		}
		updatedCount += rowsAffected
	}
	var unreadCount int
	if _, err := tx.Exec(`
		UPDATE chats
		SET unread_count = MAX(unread_count - ?, 0),
		updated_at = ?
		WHERE jid = ?`, updatedCount, time.Now().Format(time.RFC3339), chatJID); err != nil {
		tx.Rollback()
		s.mu.Unlock()
		log.Printf("[store] MarkChatRead(%s) update chat error : %v (%v) ", chatJID, err, time.Since(start))
		return 0, err
	}
	if err := tx.QueryRow(`SELECT unread_count FROM chats WHERE jid = ?`, chatJID).Scan(&unreadCount); err != nil {
		tx.Rollback()
		s.mu.Unlock()
		log.Printf("[store] MarkChatRead(%s) unread count query error : %v (%v) ", chatJID, err, time.Since(start))
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		s.mu.Unlock()
		log.Printf("[store] MarkChatRead(%s) commit error : %v (%v)", chatJID, err, time.Since(start))
		return 0, err
	}
	if updatedCount > 0 {
		if lastRev > s.chatRevisions[chatJID] {
			s.chatRevisions[chatJID] = lastRev
		}
		s.chatsVersion++
	}
	s.mu.Unlock()
	if updatedCount > 0 {
		invalidateHTTPCache()
		if eventBus != nil && eventBus.SubscriberCount() > 0 {
			eventBus.Publish("read", map[string]any{
				"chatId":      chatJID,
				"unreadCount": unreadCount,
				"messageIds":  messageIDs,
			})
		}
	}
	if debugPerfLog {
		log.Printf("[store] MarkChatRead(%s) -> %d messages, %d unread remaining (%v)", chatJID, updatedCount, unreadCount, time.Since(start))
	}
	return unreadCount, nil
}

type messageCursor struct {
	Version        int    `json:"v"`
	Mode           string `json:"mode"`
	TimestampEpoch int64  `json:"timestampEpoch,omitempty"`
	ID             string `json:"id,omitempty"`
	Revision       int64  `json:"revision,omitempty"`
}

func (s *UserDataStore) GetMessages(chatJID string, limit int, before, after *messageCursor) ([]Message, bool, int64, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	s.initStmts()

	var latestRevision int64
	if s.chatRevisions != nil {
		if rev, ok := s.chatRevisions[chatJID]; ok {
			latestRevision = rev
		} else if err := s.db.QueryRow(`SELECT COALESCE(MAX(revision), 0) FROM messages WHERE chat_jid = ?`, chatJID).Scan(&latestRevision); err != nil {
			return nil, false, 0, err
		}
	} else if err := s.db.QueryRow(`SELECT COALESCE(MAX(revision), 0) FROM messages WHERE chat_jid = ?`, chatJID).Scan(&latestRevision); err != nil {
		return nil, false, 0, err
	}

	// Fast short-circuit: nothing changed since caller's revision cursor
	if after != nil && after.Mode == "after" && latestRevision <= after.Revision {
		return []Message{}, false, latestRevision, nil
	}

	start := time.Now()
	reverse := true
	var rows *sql.Rows
	var err error

	if before != nil {
		if s.stmts.msgsBefore != nil {
			rows, err = s.stmts.msgsBefore.Query(chatJID, before.TimestampEpoch, before.TimestampEpoch, before.ID, limit+1)
		} else {
			rows, err = s.db.Query(`SELECT id, sender_jid, text, timestamp, status, media_type, is_from_me, revision FROM messages WHERE chat_jid = ? AND (timestamp_epoch < ? OR (timestamp_epoch = ? AND id < ?)) ORDER BY timestamp_epoch DESC, id DESC LIMIT ?`,
				chatJID, before.TimestampEpoch, before.TimestampEpoch, before.ID, limit+1)
		}
	} else if after != nil && after.Mode == "after" {
		reverse = false
		if s.stmts.msgsAfterRev != nil {
			rows, err = s.stmts.msgsAfterRev.Query(chatJID, after.Revision, limit+1)
		} else {
			rows, err = s.db.Query(`SELECT id, sender_jid, text, timestamp, status, media_type, is_from_me, revision FROM messages WHERE chat_jid = ? AND revision > ? ORDER BY revision ASC LIMIT ?`,
				chatJID, after.Revision, limit+1)
		}
	} else if after != nil && after.Mode == "afterTime" {
		reverse = false
		if s.stmts.msgsAfterTime != nil {
			rows, err = s.stmts.msgsAfterTime.Query(chatJID, after.TimestampEpoch, after.TimestampEpoch, after.ID, limit+1)
		} else {
			rows, err = s.db.Query(`SELECT id, sender_jid, text, timestamp, status, media_type, is_from_me, revision FROM messages WHERE chat_jid = ? AND (timestamp_epoch > ? OR (timestamp_epoch = ? AND id > ?)) ORDER BY timestamp_epoch ASC, id ASC LIMIT ?`,
				chatJID, after.TimestampEpoch, after.TimestampEpoch, after.ID, limit+1)
		}
	} else {
		if s.stmts.msgsLatest != nil {
			rows, err = s.stmts.msgsLatest.Query(chatJID, limit+1)
		} else {
			rows, err = s.db.Query(`SELECT id, sender_jid, text, timestamp, status, media_type, is_from_me, revision FROM messages WHERE chat_jid = ? ORDER BY timestamp_epoch DESC, id DESC LIMIT ?`,
				chatJID, limit+1)
		}
	}
	if err != nil {
		log.Printf("[store] GetMessages(%s) query error: %v (%v)", chatJID, err, time.Since(start))
		return nil, false, 0, err
	}
	defer rows.Close()

	messages := make([]Message, 0, limit+1)
	for rows.Next() {
		var m Message
		var mediaType sql.NullString
		var isFromMe int

		if err := rows.Scan(&m.ID, &m.SenderID, &m.Text, &m.Timestamp, &m.Status, &mediaType, &isFromMe, &m.Revision); err != nil {
			log.Printf("[store] GetMessages(%s) row scan error: %v (%v)", chatJID, err, time.Since(start))
			return nil, false, 0, err
		}
		if mediaType.Valid {
			m.MediaType = mediaType.String
		}
		m.IsFromMe = intToBool(isFromMe)
		if m.Revision > latestRevision {
			latestRevision = m.Revision
		}
		messages = append(messages, m)
	}
	if err := rows.Err(); err != nil {
		log.Printf("[store] GetMessages(%s) rows iteration error: %v (%v)", chatJID, err, time.Since(start))
		return nil, false, 0, err
	}
	hasMore := len(messages) > limit
	if hasMore {
		messages = messages[:limit]
	}
	if reverse {
		slices.Reverse(messages)
	}
	if debugPerfLog {
		log.Printf("[store] GetMessages(%s) -> %d messages (%v)", chatJID, len(messages), time.Since(start))
	}
	return messages, hasMore, latestRevision, nil
}

func nextMessageRevision(tx *sql.Tx) (int64, error) {
	var revision int64
	err := tx.QueryRow(`UPDATE message_revision SET revision = revision + 1 WHERE singleton = 1 RETURNING revision`).Scan(&revision)
	return revision, err
}

func (s *UserDataStore) UpdateMessageStatus(messageIDs []string, status string) error {
	if len(messageIDs) == 0 {
		return nil
	}
	s.mu.Lock()
	s.ensureMapsLocked()

	start := time.Now()
	tx, err := s.db.Begin()
	if err != nil {
		s.mu.Unlock()
		log.Printf("[store] UpdateMessageStatus begin tx error: %v (%v)", err, time.Since(start))
		return err
	}
	stmt, err := tx.Prepare(`UPDATE messages SET status = ?, revision = ? WHERE id = ? AND status != ? RETURNING chat_jid`)
	if err != nil {
		log.Printf("[store] UpdateMessageStatus prepare error: %v (%v)", err, time.Since(start))
		tx.Rollback()
		s.mu.Unlock()
		return err
	}
	defer stmt.Close()

	updatedByChat := map[string][]string{}
	maxRevByChat := map[string]int64{}

	for _, id := range messageIDs {
		revision, err := nextMessageRevision(tx)
		if err != nil {
			tx.Rollback()
			s.mu.Unlock()
			return err
		}
		var chatJID string
		err = stmt.QueryRow(status, revision, id, status).Scan(&chatJID)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			log.Printf("[store] UpdateMessageStatus exec for %s error: %v (%v)", id, err, time.Since(start))
			tx.Rollback()
			s.mu.Unlock()
			return err
		}
		updatedByChat[chatJID] = append(updatedByChat[chatJID], id)
		if revision > maxRevByChat[chatJID] {
			maxRevByChat[chatJID] = revision
		}
	}
	if err := tx.Commit(); err != nil {
		s.mu.Unlock()
		log.Printf("[store] UpdateMessageStatus commit error: %v (%v)", err, time.Since(start))
		return err
	}
	if len(updatedByChat) > 0 {
		for chatJID, rev := range maxRevByChat {
			if rev > s.chatRevisions[chatJID] {
				s.chatRevisions[chatJID] = rev
			}
		}
		s.chatsVersion++
	}
	s.mu.Unlock()

	if len(updatedByChat) > 0 {
		invalidateHTTPCache()
		if eventBus != nil && eventBus.SubscriberCount() > 0 {
			for chatJID, ids := range updatedByChat {
				eventBus.Publish("status", map[string]any{
					"chatId":       chatJID,
					"messageIds":   ids,
					"status":       status,
					"latestCursor": latestRevisionCursor(maxRevByChat[chatJID]),
				})
			}
		}
	}
	return nil
}

func (s *UserDataStore) UpsertContact(contact User) error {
	s.mu.Lock()
	s.ensureMapsLocked()

	start := time.Now()
	sortName, isSaved := computeContactSortFields(contact)
	_, err := s.db.Exec(
		`INSERT INTO contacts (jid, name, avatar, push_name, status, sort_name, is_saved)
		VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(jid) DO UPDATE SET
			name = COALESCE(NULLIF(EXCLUDED.name, ''), name),
			avatar = COALESCE(NULLIF(EXCLUDED.avatar, ''), avatar),
			push_name = COALESCE(NULLIF(EXCLUDED.push_name, ''), push_name),
			status = COALESCE(NULLIF(EXCLUDED.status, ''), status),
			sort_name = COALESCE(NULLIF(COALESCE(NULLIF(EXCLUDED.name, ''), name), ''), NULLIF(COALESCE(NULLIF(EXCLUDED.push_name, ''), push_name), ''), contacts.jid),
			is_saved = CASE WHEN COALESCE(NULLIF(EXCLUDED.name, ''), name) != '' THEN 1 ELSE 0 END`,
		contact.ID, contact.Name, contact.Avatar, contact.PushName, contact.Status, sortName, isSaved,
	)
	if err != nil {
		s.mu.Unlock()
		log.Printf("[store] UpsertContact(%s) error: %v (%v)", contact.ID, err, time.Since(start))
		return err
	}
	s.contactsVersion++
	s.chatsVersion++
	s.totalContPlus1.Store(0)
	s.mu.Unlock()
	invalidateHTTPCache()
	if eventBus != nil {
		eventBus.Publish("contacts_updated", map[string]string{"id": contact.ID})
	}
	return nil
}

func (s *UserDataStore) GetContacts() ([]User, error) {
	page, err := s.GetContactsPage("", 0, 0)
	if err != nil {
		return nil, err
	}
	return page.Contacts, nil
}

func (s *UserDataStore) GetContactsPage(query string, limit, offset int) (ContactsPage, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	start := time.Now()
	q := strings.TrimSpace(query)

	var rows *sql.Rows
	var err error
	if q == "" && limit > 0 {
		s.initStmts()
		if s.stmts.contactsDefaultPg != nil {
			rows, err = s.stmts.contactsDefaultPg.Query(limit+1, offset)
		}
	}
	if rows == nil && err == nil {
		var sqlStr string
		var args []any
		if q == "" {
			sqlStr = `SELECT jid, name, avatar, push_name, status, is_saved FROM contacts ORDER BY is_saved DESC, sort_name COLLATE NOCASE, jid`
		} else {
			like := "%" + escapeLike(q) + "%"
			sqlStr = `SELECT jid, name, avatar, push_name, status, is_saved FROM contacts WHERE sort_name LIKE ? ESCAPE '\' COLLATE NOCASE OR push_name LIKE ? ESCAPE '\' COLLATE NOCASE OR jid LIKE ? ESCAPE '\' COLLATE NOCASE ORDER BY is_saved DESC, sort_name COLLATE NOCASE, jid`
			args = append(args, like, like, like)
		}
		if limit > 0 {
			sqlStr += ` LIMIT ? OFFSET ?`
			args = append(args, limit+1, offset)
		}

		rows, err = s.db.Query(sqlStr, args...)
	}
	if err != nil {
		log.Printf("[store] GetContactsPage query error: %v (%v)", err, time.Since(start))
		return ContactsPage{}, err
	}
	defer rows.Close()

	capHint := limit
	if capHint <= 0 {
		capHint = 64
	}
	contacts := make([]User, 0, capHint)
	for rows.Next() {
		var u User
		var name, avatar, pushName, status sql.NullString
		var isSaved sql.NullInt64
		if err := rows.Scan(&u.ID, &name, &avatar, &pushName, &status, &isSaved); err != nil {
			log.Printf("[store] GetContactsPage row scan error: %v (%v)", err, time.Since(start))
			return ContactsPage{}, err
		}
		if name.Valid {
			u.Name = name.String
		}
		if avatar.Valid {
			u.Avatar = avatar.String
		}
		if pushName.Valid {
			u.PushName = pushName.String
		}
		if status.Valid {
			u.Status = status.String
		}
		u.IsSaved = (isSaved.Valid && isSaved.Int64 == 1) || u.Name != ""
		if phone := phoneNumberFromJID(u.ID); phone != "" {
			u.PhoneNumber = phone
		}
		contacts = append(contacts, u)
	}
	if err := rows.Err(); err != nil {
		return ContactsPage{}, err
	}

	hasMore := false
	if limit > 0 && len(contacts) > limit {
		hasMore = true
		contacts = contacts[:limit]
	}

	total := len(contacts)
	if limit > 0 {
		if q == "" {
			if cached := s.totalContPlus1.Load(); cached > 0 {
				total = int(cached - 1)
			} else if err := s.db.QueryRow(`SELECT COUNT(*) FROM contacts`).Scan(&total); err == nil {
				s.totalContPlus1.Store(int64(total) + 1)
			}
		} else if hasMore {
			total = offset + len(contacts) + 1
		} else {
			total = offset + len(contacts)
		}
	}

	var nextOffset *int
	if hasMore {
		next := offset + len(contacts)
		nextOffset = &next
	}

	if debugPerfLog {
		log.Printf("[store] GetContactsPage -> %d contacts (%v)", len(contacts), time.Since(start))
	}
	return ContactsPage{
		Contacts:   contacts,
		Total:      total,
		HasMore:    hasMore,
		NextOffset: nextOffset,
	}, nil
}

func (s *UserDataStore) SetChatAvatar(jid, avatar string) error {
	s.mu.Lock()
	s.ensureMapsLocked()

	start := time.Now()
	_, err := s.db.Exec(
		`UPDATE chats
		SET avatar = ?,
		    updated_at = ?
		WHERE jid = ?`,
		avatar,
		time.Now().Format(time.RFC3339),
		jid,
	)
	if err != nil {
		s.mu.Unlock()
		log.Printf("[store] SetChatAvatar(%s) error: %v (%v)", jid, err, time.Since(start))
		return err
	}
	s.chatsVersion++
	s.mu.Unlock()
	invalidateHTTPCache()
	if eventBus != nil {
		eventBus.Publish("chats_updated", map[string]string{"chatId": jid})
	}
	return nil
}

func (s *UserDataStore) SetContactAvatar(jid, avatar string) error {
	s.mu.Lock()
	s.ensureMapsLocked()

	start := time.Now()
	_, err := s.db.Exec(
		`INSERT INTO contacts (jid, avatar, sort_name, is_saved)
		VALUES (?, ?, ?, 0)
		ON CONFLICT(jid) DO UPDATE SET
			avatar = excluded.avatar`,
		jid,
		avatar,
		jid,
	)
	if err != nil {
		s.mu.Unlock()
		log.Printf("[store] SetContactAvatar(%s) error: %v (%v)", jid, err, time.Since(start))
		return err
	}
	s.contactsVersion++
	s.chatsVersion++
	s.totalContPlus1.Store(0)
	s.mu.Unlock()
	invalidateHTTPCache()
	if eventBus != nil {
		eventBus.Publish("contacts_updated", map[string]string{"id": jid})
	}
	return nil
}

// SearchMessages performs full-text search across messages with optional filters.
func (s *UserDataStore) SearchMessages(q, senderJID, mediaType, afterTS string, limit, offset int) ([]Message, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	start := time.Now()
	var afterEpoch int64
	if afterTS != "" {
		var err error
		afterEpoch, err = timestampEpoch(afterTS)
		if err != nil {
			return nil, err
		}
	}
	query := `SELECT m.id, m.chat_jid, m.sender_jid, m.text, m.timestamp, m.status, m.media_type, m.is_from_me
		FROM messages m
		JOIN messages_fts fts ON m.rowid = fts.rowid
		WHERE messages_fts MATCH ?
		AND (? == '' OR m.sender_jid = ?)
		AND (? == '' OR m.media_type = ?)
		AND (? == '' OR m.timestamp_epoch >= ?)
		ORDER BY m.timestamp_epoch DESC
		LIMIT ? OFFSET ?`

	rows, err := s.db.Query(query, q, senderJID, senderJID, mediaType, mediaType, afterTS, afterEpoch, limit, offset)
	if err != nil {
		log.Printf("[store] SearchMessages query error: %v (%v)", err, time.Since(start))
		return nil, err
	}
	defer rows.Close()

	var messages []Message
	for rows.Next() {
		var m Message
		var mediaType sql.NullString
		var isFromMe int

		if err := rows.Scan(&m.ID, &m.ChatJID, &m.SenderID, &m.Text, &m.Timestamp, &m.Status, &mediaType, &isFromMe); err != nil {
			log.Printf("[store] SearchMessages row scan error: %v (%v)", err, time.Since(start))
			return nil, err
		}
		if mediaType.Valid {
			m.MediaType = mediaType.String
		}
		m.IsFromMe = intToBool(isFromMe)
		messages = append(messages, m)
	}
	if err := rows.Err(); err != nil {
		log.Printf("[store] SearchMessages rows iteration error: %v (%v)", err, time.Since(start))
		return nil, err
	}
	if debugPerfLog {
		log.Printf("[store] SearchMessages -> %d results (%v)", len(messages), time.Since(start))
	}
	return messages, nil
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func intToBool(i int) bool {
	return i == 1
}

func (s *UserDataStore) GetMessagesAnchoredAtOldestUnread(chatJID string, limit int) ([]Message, bool, bool, int64, error) {
	s.mu.RLock()
	s.initStmts()

	var latestRevision int64
	if s.chatRevisions != nil {
		if rev, ok := s.chatRevisions[chatJID]; ok {
			latestRevision = rev
		} else if err := s.db.QueryRow(`SELECT COALESCE(MAX(revision), 0) FROM messages WHERE chat_jid = ?`, chatJID).Scan(&latestRevision); err != nil {
			s.mu.RUnlock()
			return nil, false, false, 0, err
		}
	} else if err := s.db.QueryRow(`SELECT COALESCE(MAX(revision), 0) FROM messages WHERE chat_jid = ?`, chatJID).Scan(&latestRevision); err != nil {
		s.mu.RUnlock()
		return nil, false, false, 0, err
	}

	var anchorID string
	var anchorEpoch int64
	var err error

	if s.stmts.oldestUnread != nil {
		err = s.stmts.oldestUnread.QueryRow(chatJID).Scan(&anchorID, &anchorEpoch)
	} else {
		err = s.db.QueryRow(`
		SELECT id, timestamp_epoch
		FROM messages
		WHERE chat_jid = ?
		AND is_from_me = 0
		AND status != 'read'
		ORDER BY timestamp_epoch ASC, id ASC
		LIMIT 1`, chatJID).Scan(&anchorID, &anchorEpoch)
	}

	if errors.Is(err, sql.ErrNoRows) {
		s.mu.RUnlock()
		messages, hasMore, rev, err := s.GetMessages(chatJID, limit, nil, nil)
		return messages, hasMore, false, rev, err
	}

	if err != nil {
		s.mu.RUnlock()
		return nil, false, false, 0, err
	}

	defer s.mu.RUnlock()

	beforeLimit := limit / 2
	afterLimit := limit - beforeLimit

	older, hasOlder, err := s.getMessagesBeforeAnchor(chatJID, anchorEpoch, anchorID, beforeLimit)
	if err != nil {
		return nil, false, false, 0, err
	}

	newer, hasNewer, err := s.getMessagesFromAnchor(chatJID, anchorEpoch, anchorID, afterLimit)
	if err != nil {
		return nil, false, false, 0, err
	}

	messages := append(older, newer...)
	for _, m := range messages {
		if m.Revision > latestRevision {
			latestRevision = m.Revision
		}
	}
	return messages, hasOlder, hasNewer, latestRevision, nil
}

func (s *UserDataStore) getMessagesBeforeAnchor(chatJID string, anchorEpoch int64, anchorID string, limit int) ([]Message, bool, error) {
	if limit <= 0 {
		return []Message{}, false, nil
	}
	var rows *sql.Rows
	var err error
	if s.stmts.msgsBefore != nil {
		rows, err = s.stmts.msgsBefore.Query(chatJID, anchorEpoch, anchorEpoch, anchorID, limit+1)
	} else {
		rows, err = s.db.Query(`
		SELECT id, sender_jid, text, timestamp, status, media_type, is_from_me, revision
		FROM messages
		WHERE chat_jid = ?
		  AND (timestamp_epoch < ? OR (timestamp_epoch = ? AND id < ?))
		ORDER BY timestamp_epoch DESC, id DESC
		LIMIT ?`,
			chatJID, anchorEpoch, anchorEpoch, anchorID, limit+1)
	}
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	messages, err := scanMessageRows(rows)
	if err != nil {
		return nil, false, err
	}
	hasOlder := len(messages) > limit
	if hasOlder {
		messages = messages[:limit]
	}
	slices.Reverse(messages)
	return messages, hasOlder, nil
}

func (s *UserDataStore) getMessagesFromAnchor(chatJID string, anchorEpoch int64, anchorID string, limit int) ([]Message, bool, error) {
	if limit <= 0 {
		return []Message{}, false, nil
	}

	var rows *sql.Rows
	var err error
	if s.stmts.msgsFromAnchor != nil {
		rows, err = s.stmts.msgsFromAnchor.Query(chatJID, anchorEpoch, anchorEpoch, anchorID, limit+1)
	} else {
		rows, err = s.db.Query(`
		SELECT id, sender_jid, text, timestamp, status, media_type, is_from_me, revision
		FROM messages
		WHERE chat_jid = ?
		  AND (timestamp_epoch > ? OR (timestamp_epoch = ? AND id >= ?))
		ORDER BY timestamp_epoch ASC, id ASC
		LIMIT ?`, chatJID, anchorEpoch, anchorEpoch, anchorID, limit+1)
	}
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()

	messages, err := scanMessageRows(rows)
	if err != nil {
		return nil, false, err
	}

	hasNewer := len(messages) > limit
	if hasNewer {
		messages = messages[:limit]
	}
	return messages, hasNewer, nil
}

func scanMessageRows(rows *sql.Rows) ([]Message, error) {
	var messages []Message
	for rows.Next() {
		var message Message
		var mediaType sql.NullString
		var isFromMe int
		if err := rows.Scan(
			&message.ID,
			&message.SenderID,
			&message.Text,
			&message.Timestamp,
			&message.Status,
			&mediaType,
			&isFromMe,
			&message.Revision,
		); err != nil {
			return nil, err
		}
		message.IsFromMe = intToBool(isFromMe)
		if mediaType.Valid {
			message.MediaType = mediaType.String
		}
		messages = append(messages, message)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return messages, nil
}
