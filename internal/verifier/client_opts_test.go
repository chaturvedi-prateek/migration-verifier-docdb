package verifier

import (
	"bytes"
	"testing"

	"github.com/10gen/migration-verifier/internal/logger"
	"github.com/10gen/migration-verifier/mslices"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/event"
	"go.mongodb.org/mongo-driver/v2/mongo"
)

// TestBuildClientOpts_HTTPClient guards against a regression that segfaulted
// the driver: options built via a &options.ClientOptions{} literal leave
// HTTPClient nil, and mongo.Connect passes that field straight to
// auth.CreateAuthenticator with no nil fallback. The resulting
// OIDCAuthenticator then nil-dereferences it in its Azure/GCP callbacks
// (x/mongo/driver/auth/oidc.go, httpClient.Do), panicking inside the
// connection pool rather than returning an error.
func TestBuildClientOpts_HTTPClient(t *testing.T) {
	verifier := &Verifier{readConcernSetting: ReadConcernMajority}

	for _, uri := range []string{
		"mongodb://localhost:27017",

		// The mechanism that actually dereferences HTTPClient.
		"mongodb://localhost:27017/?authMechanism=MONGODB-OIDC" +
			"&authMechanismProperties=ENVIRONMENT:gcp,TOKEN_RESOURCE=some-resource",
	} {
		t.Run(uri, func(t *testing.T) {
			opts := verifier.buildClientOpts(uri, nil)

			require.NotNil(t, opts)
			assert.NotNil(
				t,
				opts.HTTPClient,
				"HTTPClient must be non-nil; a nil one panics the OIDC authenticator",
			)
		})
	}
}

func mustMarshalRaw(t *testing.T, doc bson.D) bson.Raw {
	t.Helper()

	raw, err := bson.Marshal(doc)
	require.NoError(t, err)

	return raw
}

func TestChangeStreamCommandMonitor_RecordsFailedChangeStreamCommandsOnly(t *testing.T) {
	var output bytes.Buffer
	zlogger := zerolog.New(&output)
	verifier := &Verifier{logger: logger.NewLogger(&zlogger, &output)}

	monitor := verifier.buildChangeStreamCommandMonitor("source")
	require.NotNil(t, monitor)
	require.NotNil(t, monitor.Started)
	require.NotNil(t, monitor.Succeeded)
	require.NotNil(t, monitor.Failed)

	ctx := t.Context()
	cmdErr := mongo.CommandError{
		Code:    17287,
		Name:    "BadQuery",
		Message: "Bad query specified",
		Labels:  mslices.Of("TransientSomehow"),
	}

	// Non-change-stream aggregate ($collStats) failure is ignored.
	monitor.Started(ctx, &event.CommandStartedEvent{
		CommandName: "aggregate",
		RequestID:   1,
		Command: mustMarshalRaw(t, bson.D{
			{"aggregate", "coll"},
			{"pipeline", bson.A{bson.D{{"$collStats", bson.D{{"storageStats", bson.D{}}}}}}},
		}),
	})
	monitor.Failed(ctx, &event.CommandFailedEvent{
		CommandFinishedEvent: event.CommandFinishedEvent{
			CommandName:  "aggregate",
			ConnectionID: "127.0.0.1:27017",
			RequestID:    1,
		},
		Failure: cmdErr,
	})
	assert.Empty(t, output.String())

	// Non-change-stream getMore failure (e.g. from find) is ignored.
	monitor.Started(ctx, &event.CommandStartedEvent{
		CommandName: "getMore",
		RequestID:   2,
		Command:     mustMarshalRaw(t, bson.D{{"getMore", int64(999)}, {"collection", "coll"}}),
	})
	monitor.Failed(ctx, &event.CommandFailedEvent{
		CommandFinishedEvent: event.CommandFinishedEvent{
			CommandName:  "getMore",
			ConnectionID: "127.0.0.1:27017",
			RequestID:    2,
		},
		Failure: cmdErr,
	})
	assert.Empty(t, output.String())

	// Failed $changeStream aggregate is logged.
	monitor.Started(ctx, &event.CommandStartedEvent{
		CommandName: "aggregate",
		RequestID:   10,
		Command: mustMarshalRaw(t, bson.D{
			{"aggregate", 1},
			{"pipeline", bson.A{bson.D{{"$changeStream", bson.D{}}}}},
		}),
	})
	monitor.Failed(ctx, &event.CommandFailedEvent{
		CommandFinishedEvent: event.CommandFinishedEvent{
			CommandName:  "aggregate",
			ConnectionID: "127.0.0.1:27017",
			RequestID:    10,
		},
		Failure: cmdErr,
	})

	// Successful $changeStream aggregate registers its cursor ID, so a
	// subsequent failed getMore on that cursor is logged.
	const csCursorID int64 = 555
	monitor.Started(ctx, &event.CommandStartedEvent{
		CommandName: "aggregate",
		RequestID:   20,
		Command: mustMarshalRaw(t, bson.D{
			{"aggregate", 1},
			{"pipeline", bson.A{bson.D{{"$changeStream", bson.D{}}}}},
		}),
	})
	monitor.Succeeded(ctx, &event.CommandSucceededEvent{
		CommandFinishedEvent: event.CommandFinishedEvent{
			CommandName: "aggregate",
			RequestID:   20,
		},
		Reply: mustMarshalRaw(t, bson.D{
			{"cursor", bson.D{{"id", csCursorID}}},
		}),
	})
	monitor.Started(ctx, &event.CommandStartedEvent{
		CommandName: "getMore",
		RequestID:   21,
		Command:     mustMarshalRaw(t, bson.D{{"getMore", csCursorID}, {"collection", "coll"}}),
	})
	monitor.Failed(ctx, &event.CommandFailedEvent{
		CommandFinishedEvent: event.CommandFinishedEvent{
			CommandName:  "getMore",
			ConnectionID: "127.0.0.1:27017",
			RequestID:    21,
		},
		Failure: cmdErr,
	})

	logOutput := output.String()
	require.Contains(t, logOutput, `"cluster":"source"`)
	require.Contains(t, logOutput, `"command":"aggregate"`)
	require.Contains(t, logOutput, `"command":"getMore"`)
	require.Contains(t, logOutput, `"requestID":10,`)
	require.Contains(t, logOutput, `"requestID":21,`)
	require.Contains(t, logOutput, `"errorCode":17287`)
	require.NotContains(t, logOutput, `"requestID":1,`)
	require.NotContains(t, logOutput, `"requestID":2,`)
	require.NotContains(t, logOutput, "resumeToken")
	require.NotContains(t, logOutput, "mongodb://")

	// After killCursors removes the cursor, failures on that cursor ID are not logged.
	output.Reset()
	monitor.Started(ctx, &event.CommandStartedEvent{
		CommandName: "killCursors",
		RequestID:   30,
		Command:     mustMarshalRaw(t, bson.D{{"killCursors", "coll"}, {"cursors", bson.A{csCursorID}}}),
	})
	monitor.Started(ctx, &event.CommandStartedEvent{
		CommandName: "getMore",
		RequestID:   31,
		Command:     mustMarshalRaw(t, bson.D{{"getMore", csCursorID}, {"collection", "coll"}}),
	})
	monitor.Failed(ctx, &event.CommandFailedEvent{
		CommandFinishedEvent: event.CommandFinishedEvent{
			CommandName:  "getMore",
			ConnectionID: "127.0.0.1:27017",
			RequestID:    31,
		},
		Failure: cmdErr,
	})
	assert.Empty(t, output.String())
}
