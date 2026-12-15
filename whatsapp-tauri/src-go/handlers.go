package main

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const (
	defaultMessageLimit = 100
	maxMessageLimit     = 200
	maxMessageTextBytes = 4096
)

func isAllowedOrigin(origin string) bool {
	if origin == "" {
		return false
	}
	for _, prefix := range []string{
		"http://localhost",
		"http://127.0.0.1",
		"tauri://localhost",
		"https://tauri.localhost",
	} {
		if origin == prefix || strings.HasPrefix(origin, prefix+":") {
			return true
		}
	}
	return false
}

func withCORS(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var start time.Time
		if debugPerfLog {
			start = time.Now()
			log.Printf("[http] %s %s from %s", r.Method, r.URL.Path, r.RemoteAddr)
		}
		origin := r.Header.Get("Origin")
		if origin != "" {
			if !isAllowedOrigin(origin) {
				http.Error(w, `{"error":"origin not allowed"}`, http.StatusForbidden)
				return
			}
			w.Header().Set("Access-Control-Allow-Origin", origin)
			w.Header().Add("Vary", "Origin")
		}
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type, If-None-Match")
		w.Header().Set("Access-Control-Expose-Headers", "ETag")
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		h(w, r)
		if debugPerfLog {
			log.Printf("[http] %s %s -> done (%v)", r.Method, r.URL.Path, time.Since(start))
		}
	}
}

func handleHealth(w http.ResponseWriter, r *http.Request) {
	mode := "go"
	if wa != nil && wa.GetStatus() == "connected" {
		mode = "whatsmeow"
	}
	writeJSON(w, r, map[string]string{
		"name":   "whatsapp-tauri",
		"status": "ok",
		"mode":   mode,
	})
}

func handleBootstrap(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w, http.MethodGet)
		return
	}

	status := "unauthenticated"
	qr := ""
	profile := Profile{}
	if wa != nil {
		status = wa.GetStatus()
		if status != "connected" {
			qr = wa.GetQR()
		} else {
			profile = wa.GetProfile()
		}
	}

	if status != "connected" || store == nil {
		writeJSON(w, r, BootstrapResponse{
			Status: status,
			QR:     qr,
		})
		return
	}

	q := r.URL.Query()
	chatLimit := parseBoundedInt(q.Get("chatLimit"), 40, 1, 200)
	prefetchChats := parseBoundedInt(q.Get("prefetchChats"), 6, 0, 12)
	prefetchMessages := parseBoundedInt(q.Get("prefetchMessages"), 30, 1, 100)

	chatsVer := store.ChatsVersion()
	etag := makeETag("boot-%d-%s-%s-%d-%d-%d", chatsVer, profile.ID, profile.PushName, chatLimit, prefetchChats, prefetchMessages)
	cacheKey := fmt.Sprintf("bootstrap:%d:%d:%d", chatLimit, prefetchChats, prefetchMessages)

	err := writeCachedJSON(w, r, cacheKey, etag, func() (any, error) {
		page, err := store.GetChatsPage(ChatQueryOptions{
			Limit:  chatLimit,
			Offset: 0,
		})
		if err != nil {
			return nil, err
		}

		var prefetchedMsgs map[string]MessagePage
		var prefetchedDetails map[string]ChatDetails
		if prefetchChats > 0 && len(page.Chats) > 0 {
			count := prefetchChats
			if count > len(page.Chats) {
				count = len(page.Chats)
			}
			prefetchedMsgs = make(map[string]MessagePage, count)
			prefetchedDetails = make(map[string]ChatDetails, count)
			var groupIDs []string
			for i := 0; i < count; i++ {
				if page.Chats[i].IsGroup {
					groupIDs = append(groupIDs, page.Chats[i].ID)
				}
			}
			var batchedParticipants map[string][]User
			if len(groupIDs) > 0 {
				store.mu.RLock()
				batchedParticipants, _ = store.getChatParticipantsBatchLocked(groupIDs)
				store.mu.RUnlock()
			}
			for i := 0; i < count; i++ {
				chatID := page.Chats[i].ID
				msgs, hasMore, latestRev, err := store.GetMessages(chatID, prefetchMessages, nil, nil)
				if err == nil {
					if msgs == nil {
						msgs = []Message{}
					}
					var olderCursor *string
					if hasMore && len(msgs) > 0 {
						olderCursor = beforeMessageCursor(msgs[0])
					}
					prefetchedMsgs[chatID] = MessagePage{
						Messages:     msgs,
						NextCursor:   olderCursor,
						LatestCursor: latestRevisionCursor(latestRev),
						HasMore:      hasMore,
						OlderCursor:  olderCursor,
						HasOlder:     hasMore,
					}
				}
				if page.Chats[i].IsGroup {
					parts := batchedParticipants[chatID]
					if parts == nil {
						parts = []User{}
					}
					prefetchedDetails[chatID] = ChatDetails{
						ChatID:       chatID,
						IsGroup:      true,
						Participants: parts,
					}
				} else if details, err := store.GetChatDetails(chatID); err == nil {
					prefetchedDetails[chatID] = details
				}
			}
		}

		chats := page.Chats
		if chats == nil {
			chats = []Chat{}
		}
		return BootstrapResponse{
			Status:             status,
			Profile:            profile,
			Chats:              chats,
			TotalChats:         page.Total,
			HasMoreChats:       page.HasMore,
			ChatsRevision:      page.Revision,
			PrefetchedMessages: prefetchedMsgs,
			PrefetchedDetails:  prefetchedDetails,
		}, nil
	})
	if err != nil {
		log.Printf("[http] GET /api/bootstrap error: %v", err)
		writeJSONError(w, "failed to load bootstrap", http.StatusInternalServerError)
	}
}

func warmBootstrapCache() {
	if wa == nil || store == nil || wa.GetStatus() != "connected" {
		return
	}
	req, err := http.NewRequest(http.MethodGet, "/api/bootstrap?chatLimit=40&prefetchChats=6&prefetchMessages=30", nil)
	if err != nil {
		return
	}
	req.Header.Set("Accept-Encoding", "gzip")
	handleBootstrap(&discardResponseWriter{header: make(http.Header)}, req)
}

type discardResponseWriter struct {
	header http.Header
}

func (d *discardResponseWriter) Header() http.Header         { return d.header }
func (d *discardResponseWriter) Write(p []byte) (int, error) { return len(p), nil }
func (d *discardResponseWriter) WriteHeader(int)             {}

func parseBoundedInt(raw string, fallback, minVal, maxVal int) int {
	if raw == "" {
		return fallback
	}
	v, err := strconv.Atoi(raw)
	if err != nil || v < minVal {
		return fallback
	}
	if v > maxVal {
		return maxVal
	}
	return v
}

func handleChats(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/api/chats" {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodGet {
		methodNotAllowed(w, http.MethodGet)
		return
	}

	q := r.URL.Query()
	opts := ChatQueryOptions{
		IncludeParticipants: q.Get("includeParticipants") == "1" || q.Get("includeParticipants") == "true",
		Filter:              q.Get("filter"),
		Search:              q.Get("q"),
	}
	if rawLimit := q.Get("limit"); rawLimit != "" {
		opts.Limit = parseBoundedInt(rawLimit, 40, 1, 500)
	}
	if rawOffset := q.Get("offset"); rawOffset != "" {
		opts.Offset = parseBoundedInt(rawOffset, 0, 0, 1000000)
	}
	if rawArchived := q.Get("archived"); rawArchived == "1" || rawArchived == "true" {
		v := true
		opts.Archived = &v
	} else if rawArchived == "0" || rawArchived == "false" {
		v := false
		opts.Archived = &v
	}
	paginated := q.Get("paginated") == "1" || q.Get("paginated") == "true"

	ver := store.ChatsVersion()
	etag := makeETag("chats-%d-%s", ver, r.URL.RawQuery)
	cacheKey := "chats:" + r.URL.RawQuery

	err := writeCachedJSON(w, r, cacheKey, etag, func() (any, error) {
		page, err := store.GetChatsPage(opts)
		if err != nil {
			return nil, err
		}
		if page.Chats == nil {
			page.Chats = []Chat{}
		}
		if paginated {
			return page, nil
		}
		return page.Chats, nil
	})
	if err != nil {
		log.Printf("[http] GET /api/chats error: %v", err)
		writeJSONError(w, "failed to fetch chats", http.StatusInternalServerError)
	}
}

func handleMessages(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/api/chats/")
	parts := strings.Split(path, "/")
	if path == r.URL.Path || parts[0] == "" || len(parts) > 2 {
		http.NotFound(w, r)
		return
	}
	chatID := parts[0]
	if len(parts) == 2 {
		switch parts[1] {
		case "send":
			if r.Method != http.MethodPost {
				methodNotAllowed(w, http.MethodPost)
				return
			}
			handleSendMessage(w, r, chatID)
			return
		case "read":
			if r.Method != http.MethodPost {
				methodNotAllowed(w, http.MethodPost)
				return
			}
			handleReadMessage(w, r, chatID)
			return
		case "details":
			if r.Method != http.MethodGet {
				methodNotAllowed(w, http.MethodGet)
				return
			}
			handleChatDetails(w, r, chatID)
			return
		case "common-groups":
			if r.Method != http.MethodGet {
				methodNotAllowed(w, http.MethodGet)
				return
			}
			handleCommonGroups(w, r, chatID)
			return
		default:
			http.NotFound(w, r)
			return
		}
	}
	if r.Method != http.MethodGet {
		methodNotAllowed(w, http.MethodGet)
		return
	}

	limit, before, after, anchor, err := messagePageParams(r)
	if err != nil {
		writeJSONError(w, "invalid pagination parameters", http.StatusBadRequest)
		return
	}

	chatRev, err := store.ChatRevision(chatID)
	if err != nil {
		log.Printf("[http] GET /api/chats/%s rev error: %v", chatID, err)
		writeJSONError(w, "failed to fetch messages", http.StatusInternalServerError)
		return
	}

	etag := makeETag("msg-%s-%d-%s", chatID, chatRev, r.URL.RawQuery)
	cacheKey := "msg:" + chatID + ":" + r.URL.RawQuery

	if anchor == "oldestUnread" {
		err := writeCachedJSON(w, r, cacheKey, etag, func() (any, error) {
			messages, hasOlder, hasNewer, latestRevision, err := store.GetMessagesAnchoredAtOldestUnread(chatID, limit)
			if err != nil {
				return nil, err
			}
			if messages == nil {
				messages = []Message{}
			}
			var olderCursor *string
			var newerCursor *string
			if len(messages) > 0 {
				if hasOlder {
					olderCursor = beforeMessageCursor(messages[0])
				}
				if hasNewer {
					newerCursor = afterTimeMessageCursor(messages[len(messages)-1])
				}
			}
			return MessagePage{
				Messages:     messages,
				NextCursor:   olderCursor,
				LatestCursor: latestRevisionCursor(latestRevision),
				HasMore:      hasOlder,
				OlderCursor:  olderCursor,
				NewerCursor:  newerCursor,
				HasOlder:     hasOlder,
				HasNewer:     hasNewer,
			}, nil
		})
		if err != nil {
			log.Printf("[http] GET /api/chats/%s error: %v", chatID, err)
			writeJSONError(w, "failed to fetch messages", http.StatusInternalServerError)
		}
		return
	}

	err = writeCachedJSON(w, r, cacheKey, etag, func() (any, error) {
		messages, hasMore, latestRevision, err := store.GetMessages(chatID, limit, before, after)
		if err != nil {
			return nil, err
		}
		if messages == nil {
			messages = []Message{}
		}
		var nextCursor *string
		revision := latestRevision
		if after != nil && after.Mode == "after" && (hasMore || len(messages) == 0) {
			revision = after.Revision
			if len(messages) > 0 {
				revision = messages[len(messages)-1].Revision
			}
		}
		latest := encodeMessageCursor(messageCursor{Version: 1, Mode: "after", Revision: revision})
		latestCursor := &latest
		var olderCursor *string
		var newerCursor *string
		hasOlder := false
		hasNewer := false
		if hasMore && len(messages) > 0 {
			message := messages[0]
			cursor := messageCursor{Version: 1, Mode: "before", ID: message.ID}
			if after != nil && after.Mode == "after" {
				message = messages[len(messages)-1]
				cursor = messageCursor{Version: 1, Mode: "after", Revision: message.Revision}
			} else if after != nil && after.Mode == "afterTime" {
				message = messages[len(messages)-1]
				cursor = messageCursor{Version: 1, Mode: "afterTime", ID: message.ID}
				epoch, _ := timestampEpoch(message.Timestamp)
				cursor.TimestampEpoch = epoch
				hasNewer = true
			} else {
				epoch, _ := timestampEpoch(message.Timestamp)
				cursor.TimestampEpoch = epoch
				hasOlder = true
			}
			encoded := encodeMessageCursor(cursor)
			nextCursor = &encoded
			if hasNewer {
				newerCursor = nextCursor
			} else if hasOlder {
				olderCursor = nextCursor
			}
		}
		return MessagePage{
			Messages:     messages,
			NextCursor:   nextCursor,
			LatestCursor: latestCursor,
			HasMore:      hasMore,
			OlderCursor:  olderCursor,
			NewerCursor:  newerCursor,
			HasOlder:     hasOlder,
			HasNewer:     hasNewer,
		}, nil
	})
	if err != nil {
		log.Printf("[http] GET /api/chats/%s error: %v", chatID, err)
		writeJSONError(w, "failed to fetch messages", http.StatusInternalServerError)
	}
}

func handleChatDetails(w http.ResponseWriter, r *http.Request, chatID string) {
	ver := store.ChatsVersion()
	etag := makeETag("details-%s-%d", chatID, ver)
	cacheKey := "details:" + chatID
	err := writeCachedJSON(w, r, cacheKey, etag, func() (any, error) {
		return store.GetChatDetails(chatID)
	})
	if err != nil {
		log.Printf("[http] GET /api/chats/%s/details error: %v", chatID, err)
		writeJSONError(w, "failed to fetch chat details", http.StatusInternalServerError)
	}
}

func handleCommonGroups(w http.ResponseWriter, r *http.Request, chatID string) {
	ver := store.ChatsVersion()
	etag := makeETag("cgroups-%s-%d", chatID, ver)
	cacheKey := "cgroups:" + chatID
	err := writeCachedJSON(w, r, cacheKey, etag, func() (any, error) {
		groups, err := store.GetCommonGroups(chatID)
		if err != nil {
			return nil, err
		}
		if groups == nil {
			groups = []Chat{}
		}
		return groups, nil
	})
	if err != nil {
		log.Printf("[http] GET /api/chats/%s/common-groups error: %v", chatID, err)
		writeJSONError(w, "failed to fetch common groups", http.StatusInternalServerError)
	}
}

func messagePageParams(r *http.Request) (int, *messageCursor, *messageCursor, string, error) {
	limit := defaultMessageLimit
	query := r.URL.Query()
	anchor := ""
	if values, ok := query["anchor"]; ok {
		if len(values) != 1 || values[0] != "oldestUnread" {
			return 0, nil, nil, "", errors.New("invalid anchor")
		}
		anchor = values[0]
	}
	if values, ok := query["limit"]; ok {
		if len(values) != 1 {
			return 0, nil, nil, "", errors.New("invalid limit")
		}
		parsed, err := strconv.Atoi(values[0])
		if err != nil || parsed < 1 || parsed > maxMessageLimit {
			return 0, nil, nil, "", errors.New("invalid limit")
		}
		limit = parsed
	}

	if _, hasBefore := query["before"]; hasBefore {
		if _, hasAfter := query["after"]; hasAfter {
			return 0, nil, nil, "", errors.New("before and after are mutually exclusive")
		}
	}
	if anchor != "" {
		if _, hasBefore := query["before"]; hasBefore {
			return 0, nil, nil, "", errors.New("anchor and before are mutually exclusive")
		}
		if _, hasAfter := query["after"]; hasAfter {
			return 0, nil, nil, "", errors.New("anchor and after are mutually exclusive")
		}
	}
	before, err := decodeMessageCursorParam(query, "before", "before")
	if err != nil {
		return 0, nil, nil, "", err
	}
	after, err := decodeMessageCursorParam(query, "after", "")
	return limit, before, after, anchor, err
}

func decodeMessageCursorParam(query map[string][]string, name, mode string) (*messageCursor, error) {
	values, ok := query[name]
	if !ok {
		return nil, nil
	}
	if len(values) != 1 || values[0] == "" {
		return nil, errors.New("invalid cursor")
	}
	decoded, err := base64.RawURLEncoding.DecodeString(values[0])
	if err != nil {
		return nil, errors.New("invalid cursor")
	}
	var cursor messageCursor
	if err := json.Unmarshal(decoded, &cursor); err != nil || cursor.Version != 1 {
		return nil, errors.New("invalid cursor")
	}
	if mode != "" && cursor.Mode != mode {
		return nil, errors.New("invalid cursor")
	}
	if mode == "" && cursor.Mode != "after" && cursor.Mode != "afterTime" {
		return nil, errors.New("invalid cursor")
	}
	if cursor.Mode == "before" && (cursor.ID == "" || cursor.TimestampEpoch == 0 || cursor.Revision != 0) {
		return nil, errors.New("invalid cursor")
	}
	if cursor.Mode == "after" && (cursor.ID != "" || cursor.TimestampEpoch != 0 || cursor.Revision < 0) {
		return nil, errors.New("invalid cursor")
	}
	if cursor.Mode == "afterTime" && (cursor.ID == "" || cursor.TimestampEpoch == 0 || cursor.Revision != 0) {
		return nil, errors.New("invalid cursor")
	}
	return &cursor, nil
}

func encodeMessageCursor(cursor messageCursor) string {
	payload, _ := json.Marshal(cursor)
	return base64.RawURLEncoding.EncodeToString(payload)
}

func latestRevisionCursor(revision int64) *string {
	encoded := encodeMessageCursor(messageCursor{Version: 1, Mode: "after", Revision: revision})
	return &encoded
}

func beforeMessageCursor(message Message) *string {
	epoch, err := timestampEpoch(message.Timestamp)
	if err != nil {
		return nil
	}
	encoded := encodeMessageCursor(messageCursor{Version: 1, Mode: "before", TimestampEpoch: epoch, ID: message.ID})
	return &encoded
}

func afterTimeMessageCursor(message Message) *string {
	epoch, err := timestampEpoch(message.Timestamp)
	if err != nil {
		return nil
	}
	encoded := encodeMessageCursor(messageCursor{Version: 1, Mode: "afterTime", TimestampEpoch: epoch, ID: message.ID})
	return &encoded
}

func handleSendMessage(w http.ResponseWriter, r *http.Request, chatID string) {
	var body struct {
		Text string `json:"text"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxMessageTextBytes+1024)
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&body); err != nil {
		writeJSONError(w, "invalid request body", http.StatusBadRequest)
		return
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		writeJSONError(w, "invalid request body", http.StatusBadRequest)
		return
	}
	if strings.TrimSpace(body.Text) == "" || len([]byte(body.Text)) > maxMessageTextBytes {
		writeJSONError(w, "text must be between 1 and 4096 bytes", http.StatusBadRequest)
		return
	}
	if wa == nil {
		writeJSONError(w, "WhatsApp is unavailable", http.StatusServiceUnavailable)
		return
	}
	message, err := wa.SendText(r.Context(), chatID, body.Text)
	if err != nil {
		log.Printf("[http] POST /api/chats/%s/send error: %v", chatID, err)
		switch {
		case errors.Is(err, errInvalidChatID):
			writeJSONError(w, "invalid chat ID", http.StatusBadRequest)
		case errors.Is(err, errWAUnavailable):
			writeJSONError(w, "WhatsApp is unavailable", http.StatusServiceUnavailable)
		case errors.Is(err, errPersistMessage):
			writeJSONError(w, "failed to store message", http.StatusInternalServerError)
		default:
			writeJSONError(w, "failed to send message", http.StatusBadGateway)
		}
		return
	}
	writeJSON(w, r, message)
}

func handleReadMessage(w http.ResponseWriter, r *http.Request, chatID string) {
	var body struct {
		SendReceipt *bool    `json:"sendReceipt"`
		MessageIds  []string `json:"messageIds"`
	}
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&body); err != nil && !errors.Is(err, io.EOF) {
		writeJSONError(w, "invalid request body", http.StatusBadRequest)
		return
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		writeJSONError(w, "invalid request body", http.StatusBadRequest)
		return
	}
	sendReceipt := true
	if body.SendReceipt != nil {
		sendReceipt = *body.SendReceipt
	}

	if wa == nil {
		writeJSONError(w, "whatsapp is unavailable", http.StatusServiceUnavailable)
		return
	}
	unreadCount, err := wa.MarkRead(r.Context(), chatID, sendReceipt, body.MessageIds)
	if err != nil {
		log.Printf("[http] POST /api/chats/%s/read error: %v", chatID, err)
		switch {
		case errors.Is(err, errInvalidChatID):
			writeJSONError(w, "invalid chat ID", http.StatusBadRequest)
		case errors.Is(err, errWAUnavailable):
			writeJSONError(w, "WhatsApp is unavailable", http.StatusServiceUnavailable)
		case errors.Is(err, errPersistMessage):
			writeJSONError(w, "failed to update local read state", http.StatusInternalServerError)
		default:
			writeJSONError(w, "failed to mark chat read", http.StatusBadGateway)
		}
		return
	}

	writeJSON(w, r, map[string]int{"unreadCount": unreadCount})
}

func writeJSONError(w http.ResponseWriter, message string, status int) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": message})
}

func methodNotAllowed(w http.ResponseWriter, methods ...string) {
	w.Header().Set("Allow", strings.Join(methods, ", "))
	http.Error(w, http.StatusText(http.StatusMethodNotAllowed), http.StatusMethodNotAllowed)
}

func handleProfile(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w, http.MethodGet)
		return
	}
	profile := Profile{}
	if wa != nil {
		profile = wa.GetProfile()
	}
	writeJSON(w, r, profile)
}

func handleAuthStatus(w http.ResponseWriter, r *http.Request) {
	status := "unauthenticated"
	qr := ""
	if wa != nil {
		status = wa.GetStatus()
		if status != "connected" {
			qr = wa.GetQR()
		}
	}
	writeJSON(w, r, map[string]string{
		"status": status,
		"qr":     qr,
	})
}

func handleAuthStart(w http.ResponseWriter, r *http.Request) {
	log.Println("[http] POST /api/auth/start requested")
	wa.StartPairing()
	status := wa.GetStatus()
	qr := wa.GetQR()
	writeJSON(w, r, map[string]string{
		"status": status,
		"qr":     qr,
	})
}

func handleAuthLogout(w http.ResponseWriter, r *http.Request) {
	log.Println("[http] POST /api/auth/logout requested")
	err := wa.Logout()
	if err != nil {
		log.Printf("[http] POST /api/auth/logout error: %v", err)
		http.Error(w, `{"error":"logout failed"}`, http.StatusInternalServerError)
		return
	}
	log.Println("[http] POST /api/auth/logout -> 200")
	w.WriteHeader(http.StatusOK)
}

func handleAuthReset(w http.ResponseWriter, r *http.Request) {
	log.Println("[http] POST /api/auth/reset requested")
	wa.ResetSession()
	log.Println("[http] POST /api/auth/reset -> 200 (session cleared)")
	w.WriteHeader(http.StatusOK)
}

func handleContacts(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w, http.MethodGet)
		return
	}

	q := r.URL.Query()
	search := q.Get("q")
	limit := 0
	if rawLimit := q.Get("limit"); rawLimit != "" {
		limit = parseBoundedInt(rawLimit, 50, 1, 500)
	}
	offset := 0
	if rawOffset := q.Get("offset"); rawOffset != "" {
		offset = parseBoundedInt(rawOffset, 0, 0, 1000000)
	}
	paginated := q.Get("paginated") == "1" || q.Get("paginated") == "true"

	ver := store.ContactsVersion()
	etag := makeETag("contacts-%d-%s", ver, r.URL.RawQuery)
	cacheKey := "contacts:" + r.URL.RawQuery

	err := writeCachedJSON(w, r, cacheKey, etag, func() (any, error) {
		page, err := store.GetContactsPage(search, limit, offset)
		if err != nil {
			return nil, err
		}
		if page.Contacts == nil {
			page.Contacts = []User{}
		}
		if paginated {
			return page, nil
		}
		return page.Contacts, nil
	})
	if err != nil {
		log.Printf("[http] GET /api/contacts error: %v", err)
		writeJSONError(w, "failed to fetch contacts", http.StatusInternalServerError)
	}
}
