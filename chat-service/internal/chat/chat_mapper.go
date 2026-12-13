package chat

import (
	"time"

	"reallive/chat-service/internal/cursor"
	"reallive/chat-service/internal/repo"
)

const isoTimestampMillis = "2006-01-02T15:04:05.000Z"

// FormatTimestamp formats a time in UTC ISO-8601 millisecond precision (matching JS Date.toISOString).
func FormatTimestamp(t time.Time) string {
	return t.UTC().Format(isoTimestampMillis)
}

// ToDocument maps validated send input and allocated metadata to a MongoDB StoredMessage.
func ToDocument(input CreateMessageInput, id string, sequence int64, createdAt time.Time) repo.StoredMessage {
	return repo.StoredMessage{
		ID:              id,
		StreamID:        input.SessionID,
		ChannelID:       input.ChannelID,
		UserID:          input.UserID,
		ClientMessageID: input.ClientMessageID,
		Sequence:        sequence,
		Content:         input.Content,
		SenderSnapshot: repo.SenderSnapshot{
			DisplayName: input.Snapshot.DisplayName,
			AvatarURL:   input.Snapshot.AvatarURL,
		},
		CreatedAt: createdAt.UTC(),
	}
}

// ToMessage maps a persisted StoredMessage to the public Message DTO.
func ToMessage(doc repo.StoredMessage) Message {
	return Message{
		ID:              doc.ID,
		Cursor:          cursor.Encode(doc.StreamID, doc.Sequence),
		StreamID:        doc.StreamID,
		ChannelID:       doc.ChannelID,
		UserID:          doc.UserID,
		ClientMessageID: doc.ClientMessageID,
		Sequence:        doc.Sequence,
		Content:         doc.Content,
		Sender: Sender{
			DisplayName: doc.SenderSnapshot.DisplayName,
			AvatarURL:   doc.SenderSnapshot.AvatarURL,
		},
		CreatedAt: FormatTimestamp(doc.CreatedAt),
	}
}

// ToHistoryPage maps stored documents and resolved bounds to a public HistoryPage.
func ToHistoryPage(streamID string, docs []repo.StoredMessage, bounds HistoryPageBounds) HistoryPage {
	items := make([]Message, 0, len(docs))
	for _, doc := range docs {
		items = append(items, ToMessage(doc))
	}

	var olderCursor *string
	if bounds.OlderSequence != nil {
		encoded := cursor.Encode(streamID, *bounds.OlderSequence)
		olderCursor = &encoded
	}
	newer := cursor.Encode(streamID, bounds.NewerSequence)

	return HistoryPage{
		Items:       items,
		OlderCursor: olderCursor,
		NewerCursor: &newer,
		HasOlder:    bounds.HasOlder,
		HasNewer:    bounds.HasNewer,
		Watermark:   cursor.Encode(streamID, bounds.Through),
	}
}
