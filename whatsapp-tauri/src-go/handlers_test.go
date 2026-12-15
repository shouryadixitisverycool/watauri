package main

import (
	"bufio"
	"compress/gzip"
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func newTestStore(t *testing.T) {
	t.Helper()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })

	oldStore := store
	store = &UserDataStore{db: db}
	t.Cleanup(func() { store = oldStore })
	if err := store.migrate(); err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
}

func insertTestMessages(t *testing.T, messages ...Message) {
	t.Helper()
	for _, message := range messages {
		message.ChatJID = "c1"
		message.SenderID = "sender"
		if err := store.InsertMessage(message); err != nil {
			t.Fatal(err)
		}
	}
}

func getMessagePage(t *testing.T, target string) (int, MessagePage) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, target, nil)
	rec := httptest.NewRecorder()
	handleMessages(rec, req)
	var page MessagePage
	if rec.Code == http.StatusOK {
		if err := json.NewDecoder(rec.Body).Decode(&page); err != nil {
			t.Fatal(err)
		}
	}
	return rec.Code, page
}

func TestHandleMessagesPaginatesAtPageBoundaries(t *testing.T) {
	newTestStore(t)
	insertTestMessages(t,
		Message{ID: "m1", Timestamp: "2026-07-21T10:01:00Z"},
		Message{ID: "m2", Timestamp: "2026-07-21T10:02:00Z"},
		Message{ID: "m3", Timestamp: "2026-07-21T10:03:00Z"},
		Message{ID: "m4", Timestamp: "2026-07-21T10:04:00Z"},
		Message{ID: "m5", Timestamp: "2026-07-21T10:05:00Z"},
	)

	status, first := getMessagePage(t, "/api/chats/c1?limit=2")
	if status != http.StatusOK || !first.HasMore || first.NextCursor == nil || ids(first.Messages) != "m4,m5" {
		t.Fatalf("first page = status %d, ids %q, hasMore %v, cursor %v", status, ids(first.Messages), first.HasMore, first.NextCursor)
	}
	_, second := getMessagePage(t, "/api/chats/c1?limit=2&before="+url.QueryEscape(*first.NextCursor))
	if !second.HasMore || second.NextCursor == nil || ids(second.Messages) != "m2,m3" {
		t.Fatalf("second page = ids %q, hasMore %v, cursor %v", ids(second.Messages), second.HasMore, second.NextCursor)
	}
	_, last := getMessagePage(t, "/api/chats/c1?limit=2&before="+url.QueryEscape(*second.NextCursor))
	if last.HasMore || last.NextCursor != nil || ids(last.Messages) != "m1" {
		t.Fatalf("last page = ids %q, hasMore %v, cursor %v", ids(last.Messages), last.HasMore, last.NextCursor)
	}
}

func TestHandleMessagesOrdersEqualTimestampsByIDAndFetchesDeltas(t *testing.T) {
	newTestStore(t)
	ts := "2026-07-21T10:00:00Z"
	insertTestMessages(t,
		Message{ID: "a", Timestamp: ts},
		Message{ID: "b", Timestamp: ts},
		Message{ID: "c", Timestamp: ts},
	)

	_, first := getMessagePage(t, "/api/chats/c1?limit=2")
	if ids(first.Messages) != "b,c" || first.NextCursor == nil {
		t.Fatalf("first page ids = %q, cursor = %v", ids(first.Messages), first.NextCursor)
	}
	_, older := getMessagePage(t, "/api/chats/c1?before="+url.QueryEscape(*first.NextCursor))
	if ids(older.Messages) != "a" {
		t.Fatalf("older page ids = %q", ids(older.Messages))
	}
	if first.LatestCursor == nil {
		t.Fatal("first page has no latest cursor")
	}
	insertTestMessages(t, Message{ID: "d", Timestamp: ts}, Message{ID: "e", Timestamp: ts})
	_, delta := getMessagePage(t, "/api/chats/c1?limit=1&after="+url.QueryEscape(*first.LatestCursor))
	if ids(delta.Messages) != "d" || !delta.HasMore || delta.NextCursor == nil {
		t.Fatalf("delta = ids %q, hasMore %v, cursor %v", ids(delta.Messages), delta.HasMore, delta.NextCursor)
	}
}

func TestHandleMessagesRejectsInvalidPagination(t *testing.T) {
	newTestStore(t)
	valid := encodeMessageCursor(messageCursor{Version: 1, Mode: "before", TimestampEpoch: 1, ID: "m1"})
	missingEpoch := encodeMessageCursor(messageCursor{Version: 1, Mode: "before", ID: "m1"})
	after := encodeMessageCursor(messageCursor{Version: 1, Mode: "after", Revision: 1})
	tests := []string{
		"/api/chats/c1?limit=",
		"/api/chats/c1?limit=0",
		"/api/chats/c1?limit=201",
		"/api/chats/c1?limit=nope",
		"/api/chats/c1?limit=1&limit=2",
		"/api/chats/c1?anchor=",
		"/api/chats/c1?anchor=nope",
		"/api/chats/c1?anchor=oldestUnread&anchor=oldestUnread",
		"/api/chats/c1?before=not-base64!",
		"/api/chats/c1?after=",
		"/api/chats/c1?before=" + valid + "&after=" + valid,
		"/api/chats/c1?anchor=oldestUnread&before=" + valid,
		"/api/chats/c1?anchor=oldestUnread&after=" + after,
		"/api/chats/c1?before=" + missingEpoch,
		"/api/chats/c1?after=" + valid,
		"/api/chats/c1?before=" + after,
	}
	for _, target := range tests {
		t.Run(target, func(t *testing.T) {
			status, _ := getMessagePage(t, target)
			if status != http.StatusBadRequest {
				t.Fatalf("status = %d, want %d", status, http.StatusBadRequest)
			}
		})
	}
}

func ids(messages []Message) string {
	result := ""
	for i, message := range messages {
		if i > 0 {
			result += ","
		}
		result += message.ID
	}
	return result
}

func TestHandleMessagesAcceptsChatIDPath(t *testing.T) {
	newTestStore(t)

	req := httptest.NewRequest(http.MethodGet, "/api/chats/c1", nil)
	rec := httptest.NewRecorder()

	handleMessages(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusOK)
	}
}

func TestHandleMessagesReturnsReceiptChanges(t *testing.T) {
	newTestStore(t)
	insertTestMessages(t, Message{ID: "m1", Timestamp: "2026-07-21T10:00:00Z", Status: "sent"})
	_, initial := getMessagePage(t, "/api/chats/c1")
	if err := store.UpdateMessageStatus([]string{"m1"}, "read"); err != nil {
		t.Fatal(err)
	}
	_, delta := getMessagePage(t, "/api/chats/c1?after="+url.QueryEscape(*initial.LatestCursor))
	if len(delta.Messages) != 1 || delta.Messages[0].ID != "m1" || delta.Messages[0].Status != "read" {
		t.Fatalf("receipt delta = %#v", delta.Messages)
	}
}

func TestHandleMessagesReturnsBackfilledChanges(t *testing.T) {
	newTestStore(t)
	insertTestMessages(t, Message{ID: "new", Timestamp: "2026-07-21T10:00:00Z"})
	_, initial := getMessagePage(t, "/api/chats/c1")
	insertTestMessages(t, Message{ID: "old", Timestamp: "2020-01-01T00:00:00Z"})
	_, delta := getMessagePage(t, "/api/chats/c1?after="+url.QueryEscape(*initial.LatestCursor))
	if ids(delta.Messages) != "old" {
		t.Fatalf("backfill delta ids = %q", ids(delta.Messages))
	}
}

func TestHandleMessagesOrdersEqualInstantsWithMixedOffsets(t *testing.T) {
	newTestStore(t)
	insertTestMessages(t,
		Message{ID: "a", Timestamp: "2026-07-21T12:00:00+02:00"},
		Message{ID: "b", Timestamp: "2026-07-21T10:00:00Z"},
		Message{ID: "c", Timestamp: "2026-07-21T10:01:00Z"},
	)
	_, first := getMessagePage(t, "/api/chats/c1?limit=2")
	if ids(first.Messages) != "b,c" || first.NextCursor == nil {
		t.Fatalf("first page ids = %q", ids(first.Messages))
	}
	_, older := getMessagePage(t, "/api/chats/c1?before="+url.QueryEscape(*first.NextCursor))
	if ids(older.Messages) != "a" {
		t.Fatalf("older page ids = %q", ids(older.Messages))
	}
}

func TestChatRoutesAreExactAndMethodSpecific(t *testing.T) {
	newTestStore(t)
	tests := []struct {
		method string
		path   string
		want   int
	}{
		{http.MethodGet, "/api/chats/c1", http.StatusOK},
		{http.MethodPost, "/api/chats/c1", http.StatusMethodNotAllowed},
		{http.MethodGet, "/api/chats/c1/send", http.StatusMethodNotAllowed},
		{http.MethodGet, "/api/chats/c1/messages", http.StatusNotFound},
		{http.MethodPost, "/api/chats/c1/send/extra", http.StatusNotFound},
	}
	for _, test := range tests {
		t.Run(test.method+" "+test.path, func(t *testing.T) {
			rec := httptest.NewRecorder()
			handleMessages(rec, httptest.NewRequest(test.method, test.path, nil))
			if rec.Code != test.want {
				t.Fatalf("status = %d, want %d", rec.Code, test.want)
			}
		})
	}
}

func TestSendMessageValidatesBeforeNetworkCall(t *testing.T) {
	oldWA := wa
	wa = nil
	t.Cleanup(func() { wa = oldWA })
	tests := []string{
		`{}`,
		`{"text":"   "}`,
		`{"text":`,
		`{"text":"ok","extra":true}`,
		`{"text":"` + strings.Repeat("x", maxMessageTextBytes+1) + `"}`,
	}
	for _, body := range tests {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api/chats/c1/send", strings.NewReader(body))
		handleMessages(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("body length %d: status = %d, want %d", len(body), rec.Code, http.StatusBadRequest)
		}
	}
}

func TestSendMessageReturnsInformativeJSONErrors(t *testing.T) {
	oldWA := wa
	t.Cleanup(func() { wa = oldWA })
	tests := []struct {
		name   string
		chatID string
		setup  func()
		status int
		error  string
	}{
		{"unavailable", "123@s.whatsapp.net", func() { wa = nil }, http.StatusServiceUnavailable, "WhatsApp is unavailable"},
		{"invalid chat ID", "invalid chat id", func() { wa = &WAManager{} }, http.StatusBadRequest, "invalid chat ID"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			test.setup()
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, "/api/chats/c1/send", strings.NewReader(`{"text":"hello"}`))
			handleSendMessage(rec, req, test.chatID)
			if rec.Code != test.status || rec.Header().Get("Content-Type") != "application/json" {
				t.Fatalf("status = %d, content-type = %q", rec.Code, rec.Header().Get("Content-Type"))
			}
			var body map[string]string
			if err := json.NewDecoder(rec.Body).Decode(&body); err != nil || body["error"] != test.error {
				t.Fatalf("body = %#v, err = %v", body, err)
			}
		})
	}
}

func TestMigrateBackfillsExistingMessageMetadata(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	for _, query := range []string{
		`CREATE TABLE chats (jid TEXT PRIMARY KEY, last_message_timestamp TEXT)`,
		`CREATE TABLE messages (id TEXT PRIMARY KEY, chat_jid TEXT NOT NULL, sender_jid TEXT NOT NULL, text TEXT, timestamp TEXT, status TEXT, media_type TEXT, is_from_me INTEGER)`,
		`INSERT INTO chats (jid, last_message_timestamp) VALUES ('c1', '2026-07-21T12:00:00+02:00')`,
		`INSERT INTO messages (id, chat_jid, sender_jid, text, timestamp, status, is_from_me) VALUES ('m1', 'c1', 'sender', 'hello', '2026-07-21T12:00:00+02:00', 'sent', 0)`,
	} {
		if _, err := db.Exec(query); err != nil {
			t.Fatal(err)
		}
	}
	s := &UserDataStore{db: db}
	if err := s.migrate(); err != nil {
		t.Fatal(err)
	}
	messages, _, revision, err := s.GetMessages("c1", 10, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if ids(messages) != "m1" || revision == 0 {
		t.Fatalf("messages = %q, revision = %d", ids(messages), revision)
	}
	var epoch int64
	if err := db.QueryRow(`SELECT timestamp_epoch FROM messages WHERE id = 'm1'`).Scan(&epoch); err != nil || epoch == 0 {
		t.Fatalf("epoch = %d, err = %v", epoch, err)
	}
}

func TestChatsPaginationDetailsCommonGroupsAndETag(t *testing.T) {
	newTestStore(t)
	invalidateHTTPCache()

	_ = store.UpsertContact(User{ID: "1001@s.whatsapp.net", Name: "Alice", Avatar: "https://example.com/a.jpg", Status: "online"})
	_ = store.UpsertContact(User{ID: "2002@lid", PushName: "BobPush"})
	_ = store.UpsertJIDMapping("2002@lid", "1001@s.whatsapp.net")

	_ = store.UpsertChat(Chat{ID: "1001@s.whatsapp.net", IsGroup: false})
	_ = store.UpsertChat(Chat{ID: "g1@g.us", Name: ptr("Core Team"), IsGroup: true})
	_ = store.UpsertChatParticipant("g1@g.us", "2002@lid", 1)

	_ = store.InsertMessage(Message{
		ID: "msg-1", ChatJID: "1001@s.whatsapp.net", SenderID: "1001@s.whatsapp.net",
		Text: "Hi there", Timestamp: "2026-07-21T10:00:00Z", Status: "received",
	})
	_ = store.InsertMessage(Message{
		ID: "msg-2", ChatJID: "g1@g.us", SenderID: "2002@lid",
		Text: "Group ping", Timestamp: "2026-07-21T10:05:00Z", Status: "received",
	})

	// Paginated chats omit participants in summary mode and return gzip + ETag
	req := httptest.NewRequest(http.MethodGet, "/api/chats?limit=1&paginated=1", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	rec := httptest.NewRecorder()
	handleChats(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	etag := rec.Header().Get("ETag")
	if etag == "" {
		t.Fatal("missing ETag header on /api/chats")
	}

	var body io.Reader = rec.Body
	if rec.Header().Get("Content-Encoding") == "gzip" {
		gr, err := gzip.NewReader(rec.Body)
		if err != nil {
			t.Fatal(err)
		}
		defer gr.Close()
		body = gr
	}
	var page ChatsPage
	if err := json.NewDecoder(body).Decode(&page); err != nil {
		t.Fatal(err)
	}
	if len(page.Chats) != 1 || page.Chats[0].ID != "g1@g.us" || !page.HasMore || len(page.Chats[0].Participants) != 0 {
		t.Fatalf("unexpected chats page: %+v", page)
	}
	if page.Chats[0].LastMessage == nil || page.Chats[0].LastMessage.SenderName != "Alice" {
		t.Fatalf("expected resolved senderName Alice on group lastMessage, got %+v", page.Chats[0].LastMessage)
	}

	// Conditional ETag returns 304 Not Modified with empty body
	req304 := httptest.NewRequest(http.MethodGet, "/api/chats?limit=1&paginated=1", nil)
	req304.Header.Set("If-None-Match", etag)
	rec304 := httptest.NewRecorder()
	handleChats(rec304, req304)
	if rec304.Code != http.StatusNotModified || rec304.Body.Len() != 0 {
		t.Fatalf("conditional status = %d, len = %d", rec304.Code, rec304.Body.Len())
	}

	// Chat details for group returns resolved participant
	recDetails := httptest.NewRecorder()
	handleMessages(recDetails, httptest.NewRequest(http.MethodGet, "/api/chats/g1@g.us/details", nil))
	if recDetails.Code != http.StatusOK {
		t.Fatalf("details status = %d", recDetails.Code)
	}
	var details ChatDetails
	if err := json.NewDecoder(recDetails.Body).Decode(&details); err != nil {
		t.Fatal(err)
	}
	if !details.IsGroup || len(details.Participants) != 1 || details.Participants[0].Name != "Alice" {
		t.Fatalf("unexpected group details: %+v", details)
	}

	// Common groups resolves LID mapping cleanly
	recCG := httptest.NewRecorder()
	handleMessages(recCG, httptest.NewRequest(http.MethodGet, "/api/chats/1001@s.whatsapp.net/common-groups", nil))
	if recCG.Code != http.StatusOK {
		t.Fatalf("common-groups status = %d", recCG.Code)
	}
	var commonGroups []Chat
	if err := json.NewDecoder(recCG.Body).Decode(&commonGroups); err != nil {
		t.Fatal(err)
	}
	if len(commonGroups) != 1 || commonGroups[0].ID != "g1@g.us" {
		t.Fatalf("unexpected common groups: %+v", commonGroups)
	}
}

func TestBootstrapAndContactsPagination(t *testing.T) {
	newTestStore(t)
	invalidateHTTPCache()
	oldWA := wa
	wa = &WAManager{status: "connected", store: store}
	t.Cleanup(func() { wa = oldWA })

	_, _ = store.UpsertContactsBatch([]User{
		{ID: "1@s.whatsapp.net", Name: "Zoe"},
		{ID: "2@s.whatsapp.net", Name: "Aaron"},
		{ID: "3@lid", PushName: "Charlie"},
	})
	_ = store.InsertMessage(Message{
		ID: "b1", ChatJID: "2@s.whatsapp.net", SenderID: "2@s.whatsapp.net",
		Text: "Bootstrap hello", Timestamp: "2026-07-21T11:00:00Z", Status: "received",
	})

	rec := httptest.NewRecorder()
	handleBootstrap(rec, httptest.NewRequest(http.MethodGet, "/api/bootstrap?chatLimit=10&prefetchChats=2&prefetchMessages=10", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("bootstrap status = %d", rec.Code)
	}
	var boot BootstrapResponse
	if err := json.NewDecoder(rec.Body).Decode(&boot); err != nil {
		t.Fatal(err)
	}
	if boot.Status != "connected" || len(boot.Chats) != 1 || len(boot.PrefetchedMessages["2@s.whatsapp.net"].Messages) != 1 {
		t.Fatalf("unexpected bootstrap payload: %+v", boot)
	}

	recContacts := httptest.NewRecorder()
	handleContacts(recContacts, httptest.NewRequest(http.MethodGet, "/api/contacts?limit=2&paginated=1", nil))
	var contacts ContactsPage
	if err := json.NewDecoder(recContacts.Body).Decode(&contacts); err != nil {
		t.Fatal(err)
	}
	if len(contacts.Contacts) != 2 || !contacts.HasMore || contacts.Contacts[0].Name != "Aaron" {
		t.Fatalf("unexpected contacts page: %+v", contacts)
	}

	recSearch := httptest.NewRecorder()
	handleContacts(recSearch, httptest.NewRequest(http.MethodGet, "/api/contacts?q=zoe&limit=10&paginated=1", nil))
	var searched ContactsPage
	if err := json.NewDecoder(recSearch.Body).Decode(&searched); err != nil {
		t.Fatal(err)
	}
	if len(searched.Contacts) != 1 || searched.Contacts[0].Name != "Zoe" {
		t.Fatalf("unexpected searched contacts: %+v", searched)
	}
}

func TestSSEEventsStreamsLiveMessage(t *testing.T) {
	newTestStore(t)
	oldBus := eventBus
	eventBus = newEventBus()
	t.Cleanup(func() { eventBus = oldBus })

	srv := httptest.NewServer(withCORS(handleEvents))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL, nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	reader := bufio.NewReader(resp.Body)
	// Read initial ": connected" line
	line, err := reader.ReadString('\n')
	if err != nil || !strings.Contains(line, "connected") {
		t.Fatalf("initial SSE line = %q, err = %v", line, err)
	}

	if err := store.InsertMessage(Message{
		ID: "sse-1", ChatJID: "c1", SenderID: "s1",
		Text: "instant sse", Timestamp: "2026-07-21T12:00:00Z", Status: "received",
	}); err != nil {
		t.Fatal(err)
	}

	foundEvent := false
	for i := 0; i < 6; i++ {
		l, err := reader.ReadString('\n')
		if err != nil {
			t.Fatalf("read SSE event: %v", err)
		}
		if strings.Contains(l, `"sse-1"`) {
			foundEvent = true
			break
		}
	}
	if !foundEvent {
		t.Fatal("did not receive live message SSE event")
	}
}

func TestCouncilFixesPreserveMetadataSuppressHistoryAndEnforceCORS(t *testing.T) {
	newTestStore(t)
	invalidateHTTPCache()

	// 1. EnsureChatExists must never clear unread, archived, starred, or community flags
	if err := store.UpsertChat(Chat{
		ID:          "1001@s.whatsapp.net",
		UnreadCount: 5,
		IsArchived:  true,
		IsStarred:   true,
		IsCommunity: true,
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.EnsureChatExists("1001@s.whatsapp.net", false); err != nil {
		t.Fatal(err)
	}
	chats, err := store.GetChats()
	if err != nil || len(chats) != 1 {
		t.Fatalf("GetChats = %v, %v", chats, err)
	}
	if chats[0].UnreadCount != 5 || !chats[0].IsArchived || !chats[0].IsStarred || !chats[0].IsCommunity {
		t.Fatalf("EnsureChatExists clobbered chat metadata: %+v", chats[0])
	}

	// 2. History sync insert must not increment unreadCount or emit SSE
	oldBus := eventBus
	eventBus = newEventBus()
	t.Cleanup(func() { eventBus = oldBus })
	ch, unsub := eventBus.Subscribe()
	defer unsub()

	if err := store.InsertMessageWithOptions(Message{
		ID: "hist-1", ChatJID: "1001@s.whatsapp.net", SenderID: "1001@s.whatsapp.net",
		Text: "old history", Timestamp: "2025-01-01T00:00:00Z", Status: "received",
	}, InsertMessageOptions{SkipUnreadIncrement: true, SuppressSSE: true}); err != nil {
		t.Fatal(err)
	}
	select {
	case frame := <-ch:
		t.Fatalf("expected no SSE frame for suppressed history insert, got %s", frame.event)
	default:
	}
	chats, _ = store.GetChats()
	if chats[0].UnreadCount != 5 {
		t.Fatalf("history insert mutated unreadCount = %d, want 5", chats[0].UnreadCount)
	}

	// 3. DeleteMessage cleans up failed pending send and restores previous last message
	_ = store.InsertMessageWithOptions(Message{
		ID: "pending-fail", ChatJID: "1001@s.whatsapp.net", SenderID: "me",
		Text: "failed msg", Timestamp: "2026-08-01T00:00:00Z", Status: "pending", IsFromMe: true,
	}, InsertMessageOptions{SuppressSSE: true})
	if err := store.DeleteMessage("pending-fail", "1001@s.whatsapp.net"); err != nil {
		t.Fatal(err)
	}
	chats, _ = store.GetChats()
	if chats[0].LastMessage == nil || chats[0].LastMessage.ID != "hist-1" {
		t.Fatalf("expected last message restored to hist-1, got %+v", chats[0].LastMessage)
	}

	// 4. Contacts search matches push_name for saved contacts and escapes LIKE wildcards
	_ = store.UpsertContact(User{ID: "9@s.whatsapp.net", Name: "Real Name", PushName: "Nick100%"})
	_ = store.UpsertContact(User{ID: "10@s.whatsapp.net", Name: "Other", PushName: "Nick1000"})
	page, err := store.GetContactsPage("100%", 10, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Contacts) != 1 || page.Contacts[0].ID != "9@s.whatsapp.net" {
		t.Fatalf("wildcard search returned %+v, want only 9@s.whatsapp.net", page.Contacts)
	}

	// 5. CORS allows local app origins and rejects arbitrary web origins
	h := withCORS(handleHealth)
	okReq := httptest.NewRequest(http.MethodGet, "/health", nil)
	okReq.Header.Set("Origin", "http://localhost:1420")
	okRec := httptest.NewRecorder()
	h(okRec, okReq)
	if okRec.Code != http.StatusOK || okRec.Header().Get("Access-Control-Allow-Origin") != "http://localhost:1420" {
		t.Fatalf("local origin rejected: status=%d header=%q", okRec.Code, okRec.Header().Get("Access-Control-Allow-Origin"))
	}

	badReq := httptest.NewRequest(http.MethodGet, "/health", nil)
	badReq.Header.Set("Origin", "https://evil.example.com")
	badRec := httptest.NewRecorder()
	h(badRec, badReq)
	if badRec.Code != http.StatusForbidden {
		t.Fatalf("evil origin status = %d, want 403", badRec.Code)
	}

	// 6. EventBus overflow emits resync frame
	for i := 0; i < 300; i++ {
		eventBus.Publish("message", map[string]int{"i": i})
	}
	gotResync := false
	for len(ch) > 0 {
		if (<-ch).event == "resync" {
			gotResync = true
		}
	}
	if !gotResync {
		t.Fatal("expected resync frame after subscriber buffer overflow")
	}
}
