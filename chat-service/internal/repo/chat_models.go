package repo

import "time"

// SenderSnapshot stores the immutable sender profile captured when a message is sent.
type SenderSnapshot struct {
	DisplayName string  `bson:"display_name"`
	AvatarURL   *string `bson:"avatar_url"`
}

// StoredMessage is the MongoDB document stored in the chat_messages collection.
type StoredMessage struct {
	ID              string         `bson:"_id"`
	StreamID        string         `bson:"stream_id"`
	ChannelID       string         `bson:"channel_id"`
	UserID          string         `bson:"user_id"`
	ClientMessageID string         `bson:"client_message_id"`
	Sequence        int64          `bson:"sequence"`
	Content         string         `bson:"content"`
	SenderSnapshot  SenderSnapshot `bson:"sender_snapshot"`
	CreatedAt       time.Time      `bson:"created_at"`
}

// Counter is the MongoDB document stored in the chat_counters collection.
type Counter struct {
	ID    string `bson:"_id"`
	Value int64  `bson:"value"`
}

// HistoryRange bounds a cursor-paginated history query.
type HistoryRange struct {
	Through int64
	Before  *int64
	After   *int64
}
