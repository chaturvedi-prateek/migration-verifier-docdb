package verifier

import (
	"context"
	"testing"

	"github.com/10gen/migration-verifier/contextplus"
	"github.com/10gen/migration-verifier/mmongo"
	"github.com/10gen/migration-verifier/mslices"
	"github.com/mongodb-labs/migration-tools/option"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

func TestPersistChangeEvents_NilClusterTime(t *testing.T) {
	metaClient, err := mongo.Connect(options.Client().ApplyURI("mongodb://127.0.0.1:1"))
	require.NoError(t, err)

	v := NewVerifier(VerifierSettings{}, "stdout")
	t.Cleanup(func() {
		mmongo.DisconnectOrWarn(context.WithoutCancel(t.Context()), v.logger, metaClient)
	})
	v.metaClient = metaClient
	v.metaDBName = "migration_verification_metadata"

	reader := &ChangeStreamReader{
		ChangeReaderCommon: newChangeReaderCommon(src),
	}

	rawDoc, err := bson.Marshal(bson.D{{"_id", "doc1"}})
	require.NoError(t, err)

	docID := bson.Raw(rawDoc).Lookup("_id")

	batch := eventBatch{
		events: mslices.Of(ParsedEvent{
			OpType:      "insert",
			Ns:          &Namespace{DB: "testdb", Coll: "testcoll"},
			DocID:       option.Some(docID),
			ClusterTime: nil,
		}),
	}

	// Cancel the context before calling PersistChangeEvents so that the event
	// processing loop executes completely without panicking on nil ClusterTime,
	// and insertRecheckDocs fails promptly on the canceled context without
	// requiring a live MongoDB server.
	ctx, cancel := contextplus.WithCancelCause(t.Context())
	cancel(context.Canceled)

	require.NotPanics(t, func() {
		err = v.PersistChangeEvents(ctx, batch, reader)
	})
	require.ErrorIs(t, err, context.Canceled)

	counts := reader.getEventRecorder().Read()
	assert.Equal(t, int64(1), counts["testdb.testcoll"].Insert)
}
