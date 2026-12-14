package verifier

import (
	"bytes"
	"testing"

	"github.com/10gen/migration-verifier/internal/logger"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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

func TestChangeStreamCommandMonitor_RecordsFailedAggregateAndGetMore(t *testing.T) {
	var output bytes.Buffer
	zlogger := zerolog.New(&output)
	verifier := &Verifier{logger: logger.NewLogger(&zlogger, &output)}

	monitor := verifier.buildChangeStreamCommandMonitor("source")
	require.NotNil(t, monitor)
	require.NotNil(t, monitor.Failed)

	for _, commandName := range []string{"aggregate", "getMore"} {
		t.Run(commandName, func(t *testing.T) {
			monitor.Failed(t.Context(), &event.CommandFailedEvent{
				CommandFinishedEvent: event.CommandFinishedEvent{
					CommandName:  commandName,
					ConnectionID: "127.0.0.1:27017",
					RequestID:    42,
				},
				Failure: mongo.CommandError{
					Code:    17287,
					Name:    "BadQuery",
					Message: "Bad query specified",
					Labels:  []string{"TransientSomehow"},
				},
			})
		})
	}

	logOutput := output.String()
	require.Contains(t, logOutput, `"cluster":"source"`)
	require.Contains(t, logOutput, `"command":"aggregate"`)
	require.Contains(t, logOutput, `"command":"getMore"`)
	require.Contains(t, logOutput, `"errorCode":17287`)
	require.NotContains(t, logOutput, "resumeToken")
	require.NotContains(t, logOutput, "mongodb://")
}
