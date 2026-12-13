package chat

import "reallive/chat-service/internal/clients"

// Sender is the public sender snapshot embedded in Message.
type Sender struct {
	DisplayName string  `json:"displayName"`
	AvatarURL   *string `json:"avatarUrl"`
}

// Message is the public JSON shape returned by history and WebSocket events.
type Message struct {
	ID              string `json:"id"`
	Cursor          string `json:"cursor"`
	StreamID        string `json:"streamId"`
	ChannelID       string `json:"channelId"`
	UserID          string `json:"userId"`
	ClientMessageID string `json:"clientMessageId"`
	Sequence        int64  `json:"sequence"`
	Content         string `json:"content"`
	Sender          Sender `json:"sender"`
	CreatedAt       string `json:"createdAt"`
}

// HistoryQuery carries optional cursor query parameters for message history.
type HistoryQuery struct {
	Before  *string
	After   *string
	Through *string
}

// HistoryPage is the public paginated history response.
type HistoryPage struct {
	Items       []Message `json:"items"`
	OlderCursor *string   `json:"olderCursor"`
	NewerCursor *string   `json:"newerCursor"`
	HasOlder    bool      `json:"hasOlder"`
	HasNewer    bool      `json:"hasNewer"`
	Watermark   string    `json:"watermark"`
}

// HistoryPageBounds carries resolved sequence bounds for mapping a HistoryPage.
type HistoryPageBounds struct {
	OlderSequence *int64
	NewerSequence int64
	Through       int64
	HasOlder      bool
	HasNewer      bool
}

// SendInput carries unvalidated send arguments supplied by a WebSocket client.
type SendInput struct {
	SessionID       string
	ClientMessageID string
	Content         string
}

// CreateMessageInput carries validated inputs used to construct a StoredMessage.
type CreateMessageInput struct {
	SessionID       string
	ChannelID       string
	UserID          string
	ClientMessageID string
	Content         string
	Snapshot        clients.Snapshot
}
