package repo

import (
	"context"
	"errors"
	"slices"
	"sync"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"go.mongodb.org/mongo-driver/v2/mongo/readconcern"
	"go.mongodb.org/mongo-driver/v2/mongo/writeconcern"

	"reallive/chat-service/internal/apperror"
)

const (
	MessagesCollectionName = "chat_messages"
	CountersCollectionName = "chat_counters"
)

// InsertHook allows tests to intercept InsertMessage calls (e.g., to inject storage or transient errors).
type InsertHook func(ctx context.Context, doc StoredMessage) error

// Repository owns MongoDB queries, writes, index management, and transaction execution.
type Repository struct {
	client   *mongo.Client
	db       *mongo.Database
	messages *mongo.Collection
	counters *mongo.Collection

	hookMu     sync.RWMutex
	insertHook InsertHook
}

// Connect creates a MongoDB client targeting the specified URI and database.
func Connect(ctx context.Context, uri, dbName string) (*Repository, error) {
	client, err := mongo.Connect(options.Client().ApplyURI(uri))
	if err != nil {
		return nil, err
	}
	if err := client.Ping(ctx, nil); err != nil {
		_ = client.Disconnect(context.Background())
		return nil, err
	}
	db := client.Database(dbName)
	return &Repository{
		client:   client,
		db:       db,
		messages: db.Collection(MessagesCollectionName),
		counters: db.Collection(CountersCollectionName),
	}, nil
}

// Disconnect cleanly closes the underlying MongoDB client.
func (r *Repository) Disconnect(ctx context.Context) error {
	if r == nil || r.client == nil {
		return nil
	}
	return r.client.Disconnect(ctx)
}

// Database returns the underlying MongoDB database (primarily for integration tests).
func (r *Repository) Database() *mongo.Database {
	return r.db
}

// MessagesCollection returns the chat_messages collection (primarily for integration tests).
func (r *Repository) MessagesCollection() *mongo.Collection {
	return r.messages
}

// CountersCollection returns the chat_counters collection (primarily for integration tests).
func (r *Repository) CountersCollection() *mongo.Collection {
	return r.counters
}

// SetInsertHook registers or clears an optional hook called before inserting a message.
func (r *Repository) SetInsertHook(hook InsertHook) {
	r.hookMu.Lock()
	r.insertHook = hook
	r.hookMu.Unlock()
}

// Ready verifies that MongoDB is running as a replica set and both required unique indexes exist.
func (r *Repository) Ready(ctx context.Context) error {
	if r == nil || r.client == nil || r.db == nil {
		return apperror.Unavailable()
	}

	var hello struct {
		SetName string `bson:"setName"`
	}
	if err := r.client.Database("admin").RunCommand(ctx, bson.D{{Key: "hello", Value: 1}}).Decode(&hello); err != nil {
		return err
	}
	if hello.SetName == "" {
		return errors.New("Chat requires a MongoDB replica set")
	}

	cursor, err := r.messages.Indexes().List(ctx)
	if err != nil {
		return err
	}
	defer cursor.Close(ctx)

	type indexDoc struct {
		Unique bool   `bson:"unique"`
		Key    bson.D `bson:"key"`
	}
	var indexes []indexDoc
	if err := cursor.All(ctx, &indexes); err != nil {
		return err
	}

	required := [][]string{
		{"stream_id", "sequence"},
		{"stream_id", "user_id", "client_message_id"},
	}
	for _, reqKeys := range required {
		found := false
		for _, idx := range indexes {
			if idx.Unique && indexKeysMatchAscending(idx.Key, reqKeys) {
				found = true
				break
			}
		}
		if !found {
			return errors.New("Required chat indexes are missing; run chat-service db-indexes")
		}
	}
	return nil
}

// EnsureIndexes ensures chat_messages and chat_counters collections and required unique indexes exist.
func (r *Repository) EnsureIndexes(ctx context.Context) error {
	existing, err := r.db.ListCollectionNames(ctx, bson.D{})
	if err != nil {
		return err
	}
	for _, name := range []string{MessagesCollectionName, CountersCollectionName} {
		if !slices.Contains(existing, name) {
			if err := r.db.CreateCollection(ctx, name); err != nil && !isNamespaceExists(err) {
				return err
			}
		}
	}

	models := []mongo.IndexModel{
		{
			Keys: bson.D{
				{Key: "stream_id", Value: 1},
				{Key: "sequence", Value: 1},
			},
			Options: options.Index().SetName("stream_sequence").SetUnique(true),
		},
		{
			Keys: bson.D{
				{Key: "stream_id", Value: 1},
				{Key: "user_id", Value: 1},
				{Key: "client_message_id", Value: 1},
			},
			Options: options.Index().SetName("stream_sender_request").SetUnique(true),
		},
	}
	_, err = r.messages.Indexes().CreateMany(ctx, models)
	return err
}

// WithTransaction executes fn inside a MongoDB snapshot/majority transaction with driver retries.
func (r *Repository) WithTransaction(ctx context.Context, fn func(ctx context.Context) error) error {
	session, err := r.client.StartSession()
	if err != nil {
		return err
	}
	defer session.EndSession(context.Background())

	txnOpts := options.Transaction().
		SetReadConcern(readconcern.Snapshot()).
		SetWriteConcern(writeconcern.Majority())

	_, err = session.WithTransaction(ctx, func(sc context.Context) (any, error) {
		return nil, fn(sc)
	}, txnOpts)
	return err
}

// FindCounterBySessionID retrieves the sequence counter for streamID, or nil if absent.
func (r *Repository) FindCounterBySessionID(ctx context.Context, streamID string) (*Counter, error) {
	var counter Counter
	err := r.counters.FindOne(ctx, bson.D{{Key: "_id", Value: streamID}}).Decode(&counter)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &counter, nil
}

// FindByClientMessageID retrieves a previously persisted message matching the idempotency tuple.
func (r *Repository) FindByClientMessageID(
	ctx context.Context,
	streamID, userID, clientMessageID string,
) (*StoredMessage, error) {
	var msg StoredMessage
	err := r.messages.FindOne(ctx, bson.D{
		{Key: "stream_id", Value: streamID},
		{Key: "user_id", Value: userID},
		{Key: "client_message_id", Value: clientMessageID},
	}).Decode(&msg)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &msg, nil
}

// IncrementCounter atomically increments and returns the sequence counter for streamID.
func (r *Repository) IncrementCounter(ctx context.Context, streamID string) (*Counter, error) {
	var counter Counter
	opts := options.FindOneAndUpdate().
		SetUpsert(true).
		SetReturnDocument(options.After)
	err := r.counters.FindOneAndUpdate(
		ctx,
		bson.D{{Key: "_id", Value: streamID}},
		bson.D{{Key: "$inc", Value: bson.D{{Key: "value", Value: int64(1)}}}},
		opts,
	).Decode(&counter)
	if err != nil {
		return nil, err
	}
	return &counter, nil
}

// InsertMessage inserts a StoredMessage document into chat_messages.
func (r *Repository) InsertMessage(ctx context.Context, doc StoredMessage) error {
	r.hookMu.RLock()
	hook := r.insertHook
	r.hookMu.RUnlock()
	if hook != nil {
		if err := hook(ctx, doc); err != nil {
			return err
		}
	}
	_, err := r.messages.InsertOne(ctx, doc)
	return err
}

// FindMessages returns up to limit messages for streamID within rng sorted by sequence in direction (1 or -1).
func (r *Repository) FindMessages(
	ctx context.Context,
	streamID string,
	rng HistoryRange,
	direction int,
	limit int64,
) ([]StoredMessage, error) {
	seqFilter := bson.D{{Key: "$lte", Value: rng.Through}}
	if rng.Before != nil {
		seqFilter = append(seqFilter, bson.E{Key: "$lt", Value: *rng.Before})
	}
	if rng.After != nil {
		seqFilter = append(seqFilter, bson.E{Key: "$gt", Value: *rng.After})
	}

	opts := options.Find().
		SetSort(bson.D{{Key: "sequence", Value: direction}}).
		SetLimit(limit)

	cur, err := r.messages.Find(ctx, bson.D{
		{Key: "stream_id", Value: streamID},
		{Key: "sequence", Value: seqFilter},
	}, opts)
	if err != nil {
		return nil, err
	}
	defer cur.Close(ctx)

	var rows []StoredMessage
	if err := cur.All(ctx, &rows); err != nil {
		return nil, err
	}
	return rows, nil
}

// ExistsBefore reports whether any message exists with sequence < seq and sequence <= through.
func (r *Repository) ExistsBefore(ctx context.Context, streamID string, sequence, through int64) (bool, error) {
	var found struct {
		ID string `bson:"_id"`
	}
	err := r.messages.FindOne(
		ctx,
		bson.D{
			{Key: "stream_id", Value: streamID},
			{Key: "sequence", Value: bson.D{
				{Key: "$lt", Value: sequence},
				{Key: "$lte", Value: through},
			}},
		},
		options.FindOne().SetProjection(bson.D{{Key: "_id", Value: 1}}),
	).Decode(&found)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

// ExistsAfter reports whether any message exists with sequence > seq and sequence <= through.
func (r *Repository) ExistsAfter(ctx context.Context, streamID string, sequence, through int64) (bool, error) {
	var found struct {
		ID string `bson:"_id"`
	}
	err := r.messages.FindOne(
		ctx,
		bson.D{
			{Key: "stream_id", Value: streamID},
			{Key: "sequence", Value: bson.D{
				{Key: "$gt", Value: sequence},
				{Key: "$lte", Value: through},
			}},
		},
		options.FindOne().SetProjection(bson.D{{Key: "_id", Value: 1}}),
	).Decode(&found)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

func indexKeysMatchAscending(actual bson.D, expected []string) bool {
	if len(actual) != len(expected) {
		return false
	}
	for i, name := range expected {
		if actual[i].Key != name || !isAscendingOne(actual[i].Value) {
			return false
		}
	}
	return true
}

func isAscendingOne(v any) bool {
	switch n := v.(type) {
	case int32:
		return n == 1
	case int64:
		return n == 1
	case int:
		return n == 1
	case float64:
		return n == 1
	default:
		return false
	}
}

func isNamespaceExists(err error) bool {
	var cmdErr mongo.CommandError
	return errors.As(err, &cmdErr) && cmdErr.Code == 48
}
