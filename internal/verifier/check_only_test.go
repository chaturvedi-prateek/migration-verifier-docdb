package verifier

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/10gen/migration-verifier/contextplus"
	"github.com/10gen/migration-verifier/internal/logger"
	"github.com/10gen/migration-verifier/internal/util"
	"github.com/pkg/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// TestRunCheckOnly_DefersWritesOffUntilChangeReadersStart ensures RunCheckOnly
// enters check setup before signaling writes-off and releases its claim on
// setup failure.
func TestRunCheckOnly_DefersWritesOffUntilChangeReadersStart(t *testing.T) {
	ctx := t.Context()

	t.Run("runs setup before writes-off with uninitialized change readers", func(t *testing.T) {
		v := NewVerifier(VerifierSettings{}, "stdout")
		v.SetMetaDBName("migration_verification_metadata")

		metaClient, err := mongo.Connect(options.Client().ApplyURI("mongodb://localhost:1"))
		require.NoError(t, err)
		require.NoError(t, metaClient.Disconnect(ctx))
		v.metaClient = metaClient

		require.Nil(t, v.srcChangeReader)
		require.Nil(t, v.dstChangeReader)

		err = v.RunCheckOnly(ctx, nil)
		require.ErrorIs(t, err, mongo.ErrClientDisconnected)
		assert.False(t, v.writesOff)
		assert.False(t, v.running.Load())
	})

	t.Run("returns nil when a check is already running", func(t *testing.T) {
		v := NewVerifier(VerifierSettings{}, "stdout")

		release := v.claimCheck()
		require.NotNil(t, release)
		defer release()

		assert.NoError(t, v.RunCheckOnly(ctx, nil))
		assert.False(t, v.writesOff)
	})
}

func TestWritesOffRequiresChangeReaders(t *testing.T) {
	v := NewVerifier(VerifierSettings{}, "stdout")

	require.NotPanics(t, func() {
		require.Error(t, v.WritesOff(t.Context()))
	})
	assert.False(t, v.writesOff)
}

func newWritesOffTestVerifier() (*Verifier, *ChangeStreamReader, *ChangeStreamReader) {
	v := NewVerifier(VerifierSettings{}, "stdout")
	srcReader := &ChangeStreamReader{ChangeReaderCommon: newSrcChangeReaderCommon(DDLHandlingFailAll)}
	dstReader := &ChangeStreamReader{ChangeReaderCommon: newDstChangeReaderCommon()}
	v.srcChangeReader = srcReader
	v.dstChangeReader = dstReader
	v.srcClusterInfo = &util.ClusterInfo{Flavor: util.FlavorMongoDB}
	v.dstClusterInfo = &util.ClusterInfo{Flavor: util.FlavorMongoDB}
	return v, srcReader, dstReader
}

func TestWritesOffRetryAfterTimestampFetchFailure(t *testing.T) {
	v, srcReader, dstReader := newWritesOffTestVerifier()
	fetchErr := errors.New("fetch failed")
	srcTS := bson.Timestamp{T: 10, I: 1}
	dstTS := bson.Timestamp{T: 20, I: 1}
	var calls atomic.Int32

	v.fetchClusterTime = func(
		context.Context,
		*logger.Logger,
		*mongo.Client,
		util.Flavor,
	) (bson.Timestamp, error) {
		switch calls.Add(1) {
		case 1:
			return bson.Timestamp{}, fetchErr
		case 2:
			return srcTS, nil
		case 3:
			return dstTS, nil
		default:
			t.Fatal("unexpected timestamp fetch")
			return bson.Timestamp{}, nil
		}
	}

	require.ErrorIs(t, v.WritesOff(t.Context()), fetchErr)
	assert.False(t, v.writesOff)
	select {
	case <-srcReader.writesOffTS.Ready():
		t.Fatal("source timestamp published after a failed fetch")
	default:
	}
	select {
	case <-dstReader.writesOffTS.Ready():
		t.Fatal("destination timestamp published after a failed fetch")
	default:
	}

	require.NoError(t, v.WritesOff(t.Context()))
	assert.True(t, v.writesOff)
	assert.Equal(t, srcTS, srcReader.writesOffTS.Get())
	assert.Equal(t, dstTS, dstReader.writesOffTS.Get())
	assert.EqualValues(t, 3, calls.Load())
}

func TestWritesOffSerializesConcurrentCalls(t *testing.T) {
	v, srcReader, dstReader := newWritesOffTestVerifier()
	srcTS := bson.Timestamp{T: 10, I: 1}
	dstTS := bson.Timestamp{T: 20, I: 1}
	var calls atomic.Int32
	v.fetchClusterTime = func(
		context.Context,
		*logger.Logger,
		*mongo.Client,
		util.Flavor,
	) (bson.Timestamp, error) {
		if calls.Add(1) == 1 {
			return srcTS, nil
		}
		return dstTS, nil
	}

	const callers = 8
	results := make(chan error, callers)
	start := make(chan struct{})
	for range callers {
		go func() {
			<-start
			results <- v.WritesOff(t.Context())
		}()
	}
	close(start)

	successes := 0
	for range callers {
		err := <-results
		if err == nil {
			successes++
		} else {
			assert.ErrorContains(t, err, "already set")
		}
	}

	assert.Equal(t, 1, successes)
	assert.EqualValues(t, 2, calls.Load())
	assert.Equal(t, srcTS, srcReader.writesOffTS.Get())
	assert.Equal(t, dstTS, dstReader.writesOffTS.Get())
	assert.True(t, v.writesOff)
}

type cancelOnWritesOffReader struct {
	*ChangeStreamReader
	cancel func(error)
}

func (reader *cancelOnWritesOffReader) setWritesOff(ts bson.Timestamp) {
	reader.cancel(errors.New("cancel during writes-off publication"))
	reader.ChangeStreamReader.setWritesOff(ts)
}

func TestWritesOffPublishesAtomicallyDuringCancellation(t *testing.T) {
	v, srcReader, dstReader := newWritesOffTestVerifier()
	ctx, cancel := contextplus.WithCancelCause(t.Context())
	v.srcChangeReader = &cancelOnWritesOffReader{
		ChangeStreamReader: srcReader,
		cancel:             cancel,
	}
	srcTS := bson.Timestamp{T: 10, I: 1}
	dstTS := bson.Timestamp{T: 20, I: 1}
	var calls atomic.Int32
	v.fetchClusterTime = func(
		context.Context,
		*logger.Logger,
		*mongo.Client,
		util.Flavor,
	) (bson.Timestamp, error) {
		if calls.Add(1) == 1 {
			return srcTS, nil
		}
		return dstTS, nil
	}

	require.NoError(t, v.WritesOff(ctx))
	assert.Error(t, ctx.Err())
	assert.True(t, v.writesOff)
	assert.Equal(t, srcTS, srcReader.writesOffTS.Get())
	assert.Equal(t, dstTS, dstReader.writesOffTS.Get())
}

func TestChangeReaderWritesOffSignalIsIdempotent(t *testing.T) {
	reader := &ChangeStreamReader{
		ChangeReaderCommon: newSrcChangeReaderCommon(DDLHandlingFailAll),
	}
	ts := bson.Timestamp{T: 10, I: 1}

	require.NotPanics(t, func() {
		reader.setWritesOff(ts)
		reader.setWritesOff(bson.Timestamp{T: 99, I: 99})
	})
	assert.Equal(t, ts, reader.writesOffTS.Get())
}
