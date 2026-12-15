package main

func ptr(s string) *string { return &s }

type User struct {
	ID          string `json:"id"`
	Name        string `json:"name,omitempty"`
	PushName    string `json:"pushName,omitempty"`
	Avatar      string `json:"avatar,omitempty"`
	Status      string `json:"status,omitempty"`
	PhoneNumber string `json:"phoneNumber,omitempty"`
	PhoneJID    string `json:"phoneJid,omitempty"`
	LIDJID      string `json:"lidJid,omitempty"`
	IsSaved     bool   `json:"isSaved,omitempty"`
}

type Message struct {
	ID         string `json:"id"`
	ChatJID    string `json:"chatJid,omitempty"`
	SenderID   string `json:"senderId"`
	SenderName string `json:"senderName,omitempty"`
	Text       string `json:"text"`
	Timestamp  string `json:"timestamp"`
	Status     string `json:"status"`
	MediaType  string `json:"mediaType,omitempty"`
	IsFromMe   bool   `json:"isFromMe,omitempty"`
	Revision   int64  `json:"-"`
}

type Profile struct {
	ID       string `json:"id"`
	PushName string `json:"pushName"`
}

type MessagePage struct {
	Messages     []Message `json:"messages"`
	NextCursor   *string   `json:"nextCursor,omitempty"`
	LatestCursor *string   `json:"latestCursor,omitempty"`
	HasMore      bool      `json:"hasMore"`
	OlderCursor  *string   `json:"olderCursor,omitempty"`
	NewerCursor  *string   `json:"newerCursor,omitempty"`
	HasOlder     bool      `json:"hasOlder,omitempty"`
	HasNewer     bool      `json:"hasNewer,omitempty"`
}

type Chat struct {
	ID                   string   `json:"id"`
	Participants         []User   `json:"participants,omitempty"`
	LastMessage          *Message `json:"lastMessage,omitempty"`
	UnreadCount          int      `json:"unreadCount"`
	IsGroup              bool     `json:"isGroup,omitempty"`
	Name                 *string  `json:"name,omitempty"`
	Avatar               *string  `json:"avatar,omitempty"`
	IsArchived           bool     `json:"isArchived,omitempty"`
	IsStarred            bool     `json:"isStarred,omitempty"`
	IsCommunity          bool     `json:"isCommunity,omitempty"`
	LastMessageID        string   `json:"-"`
	LastMessageText      string   `json:"-"`
	LastMessageTimestamp string   `json:"-"`
	LastMessageSender    string   `json:"-"`
	CanSend              bool     `json:"canSend"`
	IsPinned             bool     `json:"isPinned,omitempty"`
	IsMuted              bool     `json:"isMuted,omitempty"`
	IsFavorite           bool     `json:"isFavorite,omitempty"`
	IsAnnouncement       bool     `json:"isAnnouncement,omitempty"`
	IsSuspended          bool     `json:"isSuspended,omitempty"`
}

type ChatsPage struct {
	Chats      []Chat `json:"chats"`
	Total      int    `json:"total"`
	HasMore    bool   `json:"hasMore"`
	NextOffset *int   `json:"nextOffset,omitempty"`
	Revision   int64  `json:"revision"`
}

type ChatDetails struct {
	ChatID       string `json:"chatId"`
	IsGroup      bool   `json:"isGroup"`
	Contact      *User  `json:"contact,omitempty"`
	Participants []User `json:"participants,omitempty"`
}

type ContactsPage struct {
	Contacts   []User `json:"contacts"`
	Total      int    `json:"total"`
	HasMore    bool   `json:"hasMore"`
	NextOffset *int   `json:"nextOffset,omitempty"`
}

type BootstrapResponse struct {
	Status             string                 `json:"status"`
	QR                 string                 `json:"qr,omitempty"`
	Profile            Profile                `json:"profile"`
	Chats              []Chat                 `json:"chats"`
	TotalChats         int                    `json:"totalChats"`
	HasMoreChats       bool                   `json:"hasMoreChats"`
	ChatsRevision      int64                  `json:"chatsRevision"`
	PrefetchedMessages map[string]MessagePage `json:"prefetchedMessages,omitempty"`
	PrefetchedDetails  map[string]ChatDetails `json:"prefetchedDetails,omitempty"`
}
