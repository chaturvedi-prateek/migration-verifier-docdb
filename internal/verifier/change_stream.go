package verifier

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/10gen/migration-verifier/agg"
	"github.com/10gen/migration-verifier/agg/helpers"
	"github.com/10gen/migration-verifier/contextplus"
	"github.com/10gen/migration-verifier/internal/keystring"
	"github.com/10gen/migration-verifier/internal/retry"
	"github.com/10gen/migration-verifier/internal/util"
	"github.com/10gen/migration-verifier/internal/verifier/compare"
	"github.com/10gen/migration-verifier/internal/verifier/namespaces"
	"github.com/10gen/migration-verifier/main/mvflags"
	"github.com/10gen/migration-verifier/mbson"
	"github.com/10gen/migration-verifier/mmongo"
	mapset "github.com/deckarep/golang-set/v2"
	clone "github.com/huandu/go-clone/generic"
	"github.com/mongodb-labs/migration-tools/option"
	"github.com/pkg/errors"
	"github.com/samber/lo"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

var supportedEventOpTypes = mapset.NewSet(
	"insert",
	"update",
	"replace",
	"delete",
)

type mongoResourceCloser interface {
	Close(context.Context) error
}

// closeMongoResourceWithCleanup closes cursors/change streams with a bounded
// context so cancellation of the read context cannot prevent KillCursor.
func closeMongoResourceWithCleanup(resource mongoResourceCloser) {
	cleanupCtx, cleanupCancel := contextplus.WithTimeoutCause(
		context.Background(),
		10*time.Second,
		errors.New("bounded MongoDB cursor/change-stream cleanup"),
	)
	defer cleanupCancel()
	_ = resource.Close(cleanupCtx)
}

const (
	maxChangeStreamAwaitTime = time.Second

	ChangeReaderOptChangeStream = "changeStream"
)

type UnknownEventError struct {
	Event             bson.Raw
	AllowedInWarnMost bool
}

func (uee UnknownEventError) Error() string {
	msg := fmt.Sprintf("received event with unknown optype: %+v", uee.Event)
	if uee.AllowedInWarnMost {
		msg += fmt.Sprintf("; to skip this event, run the verifier with %#q set to %#q", mvflags.DDLHandlingFlag, DDLHandlingWarnMost)
	}
	return msg
}

type ChangeStreamReader struct {
	changeStream *mongo.ChangeStream
	ChangeReaderCommon
}

var _ changeReader = &ChangeStreamReader{}

func (v *Verifier) newChangeStreamReader(
	namespaces []string,
	cluster whichCluster,
	client *mongo.Client,
	clusterInfo util.ClusterInfo,
) *ChangeStreamReader {
	common := lo.TernaryF(
		cluster == dst,
		newDstChangeReaderCommon,
		func() ChangeReaderCommon {
			return newSrcChangeReaderCommon(v.ddlHandling)
		},
	)

	common.namespaces = namespaces
	common.readerType = cluster
	common.watcherClient = client
	common.clusterInfo = clusterInfo

	common.logger = v.logger
	common.getMetrics = v.getMetrics
	common.metaDB = v.metaClient.Database(v.metaDBName)

	common.resumeTokenTSExtractor = extractTSFromChangeStreamResumeToken

	csr := &ChangeStreamReader{ChangeReaderCommon: common}

	csr.createIteratorCb = csr.createChangeStream
	csr.iterateCb = csr.iterateChangeStream

	return csr
}

// GetChangeStreamFilter returns an aggregation pipeline that filters
// namespaces as per configuration.
//
// Note that this omits verifier.globalFilter because we still need to
// recheck any out-filter documents that may have changed in order to
// account for filter traversals (i.e., updates that change whether a
// document matches the filter).
//
// NB: Ideally we could make the change stream give $bsonSize(fullDocument)
// and omit fullDocument, but $bsonSize was new in MongoDB 4.4, and we still
// want to verify migrations from 4.2. fullDocument is unlikely to be a
// bottleneck anyway.
func (csr *ChangeStreamReader) GetChangeStreamFilter() (pipeline mongo.Pipeline) {
	if len(csr.namespaces) == 0 {
		pipeline = mongo.Pipeline{
			{{"$match", util.ExcludePrefixesQuery(
				"ns.db",
				append(
					slices.Clone(namespaces.ExcludedDBPrefixes),
					csr.metaDB.Name(),
				),
			)}},
		}
	} else {
		filter := []bson.D{}
		for _, ns := range csr.namespaces {
			db, coll := mmongo.SplitNamespace(ns)
			filter = append(filter, bson.D{
				{"ns", bson.D{
					{"db", db},
					{"coll", coll},
				}},
			})
		}
		pipeline = mongo.Pipeline{
			{{"$match", bson.D{{"$or", filter}}}},
		}
	}

	if csr.clusterInfo.Flavor.IsDocumentDB() {
		// DocumentDB rejects $$REMOVE outright ("Feature not supported"), so
		// it cannot prune fields the way the MongoDB pipeline below does.
		//
		// That pruning is a bandwidth optimisation, not a correctness
		// requirement: ParsedEvent reads only operationType, ns, _docID,
		// fullDocument, _fullDocLen, and clusterTime, and ignores everything
		// else. So we keep just the stage that actually matters — lifting
		// documentKey._id into _docID — and let the unused fields ride along.
		//
		// The $cond guard is unnecessary here too: when an event has no
		// documentKey (a DDL event), "$documentKey._id" evaluates to missing
		// and $addFields omits the field, which is what $$REMOVE achieved.
		pipeline = append(
			pipeline,
			bson.D{
				{"$addFields", bson.D{
					{"_docID", "$documentKey._id"},
				}},
			},
		)
	} else {
		pipeline = append(
			pipeline,
			bson.D{
				{"$addFields", bson.D{
					{"_docID", agg.Cond{
						If:   helpers.Exists{"$documentKey"},
						Then: "$documentKey._id",
						Else: "$$REMOVE",
					}},

					{"updateDescription", "$$REMOVE"},
					{"wallTime", "$$REMOVE"},
					{"documentKey", "$$REMOVE"},
				}},
			},
		)
	}

	// DocumentDB reports a MongoDB version that clears this check, but it
	// permits only $match, $project, $redact, $addFields, and $replaceRoot in a
	// change stream pipeline, and $bsonSize is not available there. Without
	// this stage the reader falls back to sizing events from fullDocument,
	// which is what pre-4.4 MongoDB does too.
	if !csr.clusterInfo.Flavor.IsDocumentDB() &&
		util.ClusterHasBSONSize([2]int(csr.clusterInfo.VersionArray)) {
		pipeline = append(
			pipeline,
			bson.D{
				{"$addFields", bson.D{
					{"_fullDocLen", bson.D{{"$bsonSize", "$fullDocument"}}},
					{"fullDocument", "$$REMOVE"},
				}},
			},
		)
	}

	return pipeline
}

// This function reads a single `getMore` response into a slice.
//
// Note that this doesn’t care about the writesOff timestamp. Thus,
// if writesOff has happened and a `getMore` response’s events straddle
// the writesOff timestamp (i.e., some events precede it & others follow it),
// the verifier will enqueue rechecks from those post-writesOff events. This
// is unideal but shouldn’t impede correctness since post-writesOff events
// shouldn’t really happen anyway by definition.
// readAndHandleOneChangeEventBatch returns the number of events it read, which
// the DocumentDB writes-off drain uses to detect a quiesced stream.
func (csr *ChangeStreamReader) readAndHandleOneChangeEventBatch(
	sctx context.Context,
	ri retry.SuccessNotifier,
	cs *mongo.ChangeStream,
) (int, error) {
	eventsRead := 0
	var changeEvents []ParsedEvent

	latestEvent := option.None[ParsedEvent]()

	var batchTotalBytes int

	// The first TryNext reads the batch; the rest iterate it.
	var readDuration time.Duration
	readStart := time.Now()

	for hasEventInBatch := true; hasEventInBatch; hasEventInBatch = cs.RemainingBatchLength() > 0 {
		gotEvent := cs.TryNext(sctx)

		if eventsRead == 0 {
			readDuration = time.Since(readStart)
		}

		if cs.Err() != nil {
			return 0, errors.Wrap(cs.Err(), "change stream iteration failed")
		}

		if !gotEvent {
			break
		}

		if changeEvents == nil {
			batchSize := cs.RemainingBatchLength() + 1

			ri.NoteSuccess("received a batch of %d change event(s)", batchSize)

			changeEvents = make([]ParsedEvent, batchSize)
		}

		batchTotalBytes += len(cs.Current)

		if err := (&changeEvents[eventsRead]).UnmarshalFromBSON(cs.Current); err != nil {
			return 0, errors.Wrapf(err, "failed to decode change event to %T", changeEvents[eventsRead])
		}

		// This only logs in tests.
		csr.logger.Trace().
			Stringer("changeStream", csr).
			Any("event", changeEvents[eventsRead]).
			Int("eventsPreviouslyReadInBatch", eventsRead).
			Int("batchEvents", len(changeEvents)).
			Int("batchBytes", batchTotalBytes).
			Msg("Received a change event.")

		opType := changeEvents[eventsRead].OpType
		if !supportedEventOpTypes.Contains(opType) {
			if csr.onDDLEvent == onDDLEventAllow {
				// Destination: log and fall through so recheck_persist can count it.
				csr.logIgnoredDestDDL(cs.Current)
			} else if csr.onDDLEvent == onDDLEventWarnMost && allowedSrcDDLOpTypes.Contains(opType) {
				// Source in warnMost mode: warn and fall through to count it.
				csr.warnSourceDDL(cs.Current)
			} else {
				return 0, UnknownEventError{
					Event:             clone.Clone(cs.Current),
					AllowedInWarnMost: allowedSrcDDLOpTypes.Contains(opType),
				}
			}
		}

		// This shouldn’t happen, but just in case:
		if changeEvents[eventsRead].Ns == nil {
			return 0, errors.Errorf("Change event lacks a namespace: %+v", changeEvents[eventsRead])
		}

		eventTime := changeEvents[eventsRead].ClusterTime
		if eventTime != nil && csr.lastChangeEventTime.Load().OrZero().Before(*eventTime) {
			csr.lastChangeEventTime.Store(option.Some(*eventTime))
			latestEvent = option.Some(changeEvents[eventsRead])
		}

		eventsRead++
	}

	csr.recordRead(sctx, compare.BatchReadStats{
		Duration: readDuration,
		Docs:     eventsRead,
		Bytes:    batchTotalBytes,
	})

	sess := mongo.SessionFromContext(sctx)
	csr.updateLastSeenClusterTime(sess)
	csr.updateTimestamps(sess, cs.ResumeToken())

	if event, has := latestEvent.Get(); has {
		csr.logger.Trace().
			Stringer("changeStreamReader", csr).
			Any("event", event).
			Msg("Updated lastChangeEventTime.")
	}

	ri.NoteSuccess("parsed %d-event batch", len(changeEvents))

	// NB: We send even “empty” batches to the persistor thread because
	// even with 0 events there is still a new resume token.
	select {
	case <-sctx.Done():
		return 0, util.WrapCtxErrWithCause(sctx)
	case csr.eventBatchChan <- eventBatch{
		events:      changeEvents,
		resumeToken: cs.ResumeToken(),
	}:
	}

	ri.NoteSuccess("sent %d-event batch to handler", len(changeEvents))

	return eventsRead, nil
}

func (csr *ChangeStreamReader) iterateChangeStream(
	ctx context.Context,
	ri retry.SuccessNotifier,
	sess *mongo.Session,
) error {
	sctx := mongo.NewSessionContext(ctx, sess)

	cs := csr.changeStream

	defer closeMongoResourceWithCleanup(cs)

changeStreamLoop:
	for {
		var err error

		select {

		// If the context is canceled, return immmediately.
		case <-ctx.Done():
			err := util.WrapCtxErrWithCause(ctx)

			csr.logger.Debug().
				Err(err).
				Stringer("changeStreamReader", csr).
				Msg("Stopping iteration.")

			return err

		// If the ChangeStreamEnderChan has a message, the user has indicated that
		// source writes are ended and the migration tool is finished / committed.
		// This means we should exit rather than continue reading the change stream
		// since there should be no more events.
		case <-csr.writesOffTS.Ready():
			writesOffTs := csr.writesOffTS.Get()

			csr.logger.Debug().
				Any("writesOffTimestamp", writesOffTs).
				Msgf("%s received writesOff timestamp. Finalizing change stream.", csr)

			// DocumentDB provides no consumed-up-to marker. Its resume token
			// is opaque, the last event’s clusterTime stalls once events stop,
			// and operationTime means “the server reached T”, not “this reader
			// consumed up to T”. So instead of comparing positions we drain to
			// quiescence: keep reading until the server’s clock has passed the
			// fence and the stream has gone idle for several consecutive
			// polls.
			//
			// This is weaker than MongoDB’s exact comparison — it infers “no
			// more events” from “no events lately” — so it is deliberately
			// conservative, requiring both conditions before stopping.
			if csr.clusterInfo.Flavor.IsDocumentDB() {
				finalTs, err := csr.drainDocumentDBUntilQuiesced(sctx, ri, cs, writesOffTs)
				if err != nil {
					return err
				}

				csr.running = false
				csr.startAtTS.Store(option.Some(finalTs))

				break changeStreamLoop
			}

			// Read change events until the stream reaches the writesOffTs.
			// (i.e., the `getMore` call returns empty)
			for {
				var curTs bson.Timestamp
				curTs, err = csr.resumeTokenTSExtractor(cs.ResumeToken())
				if err != nil {
					return errors.Wrap(err, "failed to extract timestamp from change stream's resume token")
				}

				// writesOffTs never refers to a real event,
				// so we can stop once curTs >= writesOffTs.
				if !curTs.Before(writesOffTs) {
					csr.logger.Debug().
						Any("currentTimestamp", curTs).
						Any("writesOffTimestamp", writesOffTs).
						Msgf("%s has reached the writesOff timestamp. Shutting down.", csr)

					csr.running = false
					csr.startAtTS.Store(option.Some(curTs))

					break changeStreamLoop
				}

				_, err = csr.readAndHandleOneChangeEventBatch(sctx, ri, cs)
				if err != nil {
					return errors.Wrap(err, "finishing change stream after writes-off")
				}
			}

		default:
			_, err = csr.readAndHandleOneChangeEventBatch(sctx, ri, cs)
			if err != nil {
				return err
			}
		}
	}

	infoLog := csr.logger.Info()
	if ts, has := csr.lastChangeEventTime.Load().Get(); has {
		infoLog = infoLog.Any("lastEventTime", ts)
	} else {
		infoLog = infoLog.Str("lastEventTime", "none")
	}

	infoLog.
		Stringer("reader", csr).
		Msg("Change stream reader is done.")

	return nil
}

// docDBDrainIdlePolls is how many consecutive empty batches, past the
// writes-off fence, we treat as proof that a DocumentDB change stream has
// nothing left to deliver. Each empty poll costs up to maxChangeStreamAwaitTime,
// so this trades a few seconds at shutdown for confidence that no event was
// left behind.
const docDBDrainIdlePolls = 3

// drainDocumentDBUntilQuiesced reads a DocumentDB change stream until it has
// certainly delivered every event up to writesOffTs, then returns the
// timestamp reached.
//
// Termination requires two independent conditions:
//
//   - The server’s own clock, as reported by operationTime on each response,
//     has reached writesOffTs. Until then the fence simply hasn’t been passed.
//   - The stream has returned no events for docDBDrainIdlePolls consecutive
//     polls, which is our evidence that nothing remains in flight.
//
// Requiring both matters. The clock alone would let us stop while events at or
// before the fence were still undelivered; idleness alone could be satisfied by
// a momentary lull long before the fence.
func (csr *ChangeStreamReader) drainDocumentDBUntilQuiesced(
	sctx context.Context,
	ri retry.SuccessNotifier,
	cs *mongo.ChangeStream,
	writesOffTs bson.Timestamp,
) (bson.Timestamp, error) {
	csr.logger.Debug().
		Any("writesOffTimestamp", writesOffTs).
		Int("requiredIdlePolls", docDBDrainIdlePolls).
		Msgf("%s draining to quiescence.", csr)

	idlePolls := 0

	for {
		eventsRead, err := csr.readAndHandleOneChangeEventBatch(sctx, ri, cs)
		if err != nil {
			return bson.Timestamp{}, errors.Wrap(err, "finishing change stream after writes-off")
		}

		if eventsRead == 0 {
			idlePolls++
		} else {
			idlePolls = 0
		}

		// If we have consumed an event at or after the fence, then every
		// event before the fence has necessarily been consumed too, because
		// the stream delivers in order. That is the same reasoning MongoDB's
		// drain uses with the resume token, and it needs no idleness.
		//
		// Without this, the drain waits for a lull that may never come: if
		// writes continue past writesOff, the stream never goes idle and the
		// drain hangs indefinitely. Observed in testing — a writer left
		// running kept the drain alive for over three minutes until it was
		// stopped.
		if eventTs, has := csr.lastChangeEventTime.Load().Get(); has &&
			!eventTs.Before(writesOffTs) {

			csr.logger.Debug().
				Any("lastEventTimestamp", eventTs).
				Any("writesOffTimestamp", writesOffTs).
				Msgf("%s consumed an event at or past the writesOff timestamp. Shutting down.", csr)

			return eventTs, nil
		}

		// updateLastSeenClusterTime stores the session’s operationTime on
		// every batch, so this advances even while no events arrive. This is
		// the idle path: no event will ever cross the fence because nothing is
		// being written.
		serverTs, hasServerTs := csr.lastSeenClusterTime.Load().Get()

		pastFence := hasServerTs && !serverTs.Before(writesOffTs)

		if pastFence && idlePolls >= docDBDrainIdlePolls {
			csr.logger.Debug().
				Any("serverTimestamp", serverTs).
				Any("writesOffTimestamp", writesOffTs).
				Int("idlePolls", idlePolls).
				Msgf("%s has drained past the writesOff timestamp. Shutting down.", csr)

			return serverTs, nil
		}

		select {
		case <-sctx.Done():
			return bson.Timestamp{}, util.WrapCtxErrWithCause(sctx)
		default:
		}
	}
}

func (csr *ChangeStreamReader) createChangeStream(
	ctx context.Context,
	sess *mongo.Session,
) (bson.Timestamp, error) {
	pipeline := csr.GetChangeStreamFilter()
	opts := options.ChangeStream().
		SetMaxAwaitTime(maxChangeStreamAwaitTime)

	// These are MongoDB-internal change stream parameters. DocumentDB would
	// report a high enough version to pass the check but does not accept them.
	if !csr.clusterInfo.Flavor.IsDocumentDB() && csr.clusterInfo.VersionArray[0] >= 6 {
		opts = opts.SetCustomPipeline(
			bson.M{
				"showSystemEvents":   true,
				"showExpandedEvents": true,
			},
		)
	}

	savedResumeToken, err := csr.loadResumeToken(ctx)
	if err != nil {
		return bson.Timestamp{}, errors.Wrap(err, "failed to load persisted change stream resume token")
	}

	csStartLogEvent := csr.logger.Info()

	resumetoken, hasSavedToken := savedResumeToken.Get()

	if hasSavedToken {
		logEvent := csStartLogEvent.
			Stringer(resumeTokenDocID(csr.readerType), resumetoken)

		ts, err := csr.positionTimestamp(resumetoken)
		if err == nil {
			logEvent = addTimestampToLogEvent(ts, logEvent)
		} else {
			csr.logger.Warn().
				Err(err).
				Msg("Failed to extract timestamp from persisted resume token.")
		}

		logEvent.Msg("Starting change stream from persisted resume token.")

		// DocumentDB supports only resumeAfter and startAtOperationTime, never
		// startAfter, though it reports a version that clears the check.
		if !csr.clusterInfo.Flavor.IsDocumentDB() &&
			util.ClusterHasChangeStreamStartAfter([2]int(csr.clusterInfo.VersionArray)) {
			opts = opts.SetStartAfter(resumetoken)
		} else {
			opts = opts.SetResumeAfter(resumetoken)
		}
	} else {
		csStartLogEvent.Msgf("Starting change stream from current %s cluster time.", csr.readerType)
	}

	sctx := mongo.NewSessionContext(ctx, sess)

	csr.logger.Debug().
		Stringer("changeStreamReader", csr).
		Any("pipeline", pipeline).
		Msg("Opening change stream.")

	changeStream, err := csr.watcherClient.Watch(sctx, pipeline, opts)
	if err != nil {
		// A resume that fails because the history is gone must not be retried
		// or worked around: every change between the token and now went
		// unobserved, so any rechecks they would have produced are lost and
		// the verification can no longer be trusted. The run has to restart
		// from a full scan.
		//
		// DocumentDB makes this a realistic operational event rather than an
		// edge case: it retains change stream events for only 3 hours by
		// default, so an interrupted verification can outlive its own token.
		if hasSavedToken && util.IsChangeStreamHistoryLostError(err) {
			return bson.Timestamp{}, errors.Wrapf(
				err,
				"%s cannot resume from its persisted token: the server no longer retains "+
					"that point in its change stream history, so changes since then were never "+
					"observed and this verification cannot be trusted. Restart it with %#q. "+
					"To make this less likely, raise the cluster's change stream retention",
				csr,
				"--"+mvflags.CleanFlag,
			)
		}

		return bson.Timestamp{}, errors.Wrap(err, "opening change stream")
	}

	opened := false
	defer func() {
		if !opened {
			closeMongoResourceWithCleanup(changeStream)
		}
	}()

	if !hasSavedToken {
		// Usually the change stream’s initial response is empty, but sometimes
		// there are events right away. We can discard those events because
		// they’ve already happened, and our initial scan is yet to come.
		if len(changeStream.ResumeToken()) == 0 {
			_, _, err := mmongo.GetBatch(sctx, changeStream, nil, nil)
			if err != nil {
				return bson.Timestamp{}, errors.Wrap(err, "discarding change stream’s initial events")
			}
		}

		err = csr.persistResumeToken(ctx, changeStream.ResumeToken())
		if err != nil {
			return bson.Timestamp{}, errors.Wrapf(err, "persisting initial resume token")
		}
	}

	// The server timestamp as of the stream’s creation. On MongoDB this is the
	// gossiped cluster time; on DocumentDB it is the session’s operationTime.
	clusterTime, err := util.GetSessionTimestamp(sess, csr.clusterInfo.Flavor)
	if err != nil {
		return bson.Timestamp{}, errors.Wrap(err, "failed to read cluster time from session")
	}

	var startTs bson.Timestamp

	if csr.clusterInfo.Flavor.IsDocumentDB() {
		// DocumentDB’s resume token carries no timestamp we can read, so the
		// server’s own clock is the only available start position. Taking it
		// from the same session that opened the stream keeps the two ordered:
		// operationTime reflects the server state as of stream creation.
		startTs = clusterTime

		csr.logger.Debug().
			Any("operationTime", startTs).
			Stringer("changeStreamReader", csr).
			Msg("Got start timestamp from server operation time.")
	} else {
		startTs, err = csr.resumeTokenTSExtractor(changeStream.ResumeToken())
		if err != nil {
			return bson.Timestamp{}, errors.Wrap(err, "failed to extract timestamp from change stream's resume token")
		}

		// With sharded clusters the resume token might lead the cluster time
		// by 1 increment. In that case we need the actual cluster time;
		// otherwise we will get errors.
		if startTs.After(clusterTime) {
			csr.logger.Debug().
				Any("resumeTokenTimestamp", startTs).
				Any("clusterTime", clusterTime).
				Stringer("changeStreamReader", csr).
				Msg("Cluster time predates resume token; using it as start timestamp.")

			startTs = clusterTime
		} else {
			csr.logger.Debug().
				Any("resumeTokenTimestamp", startTs).
				Stringer("changeStreamReader", csr).
				Msg("Got start timestamp from change stream.")
		}
	}

	csr.changeStream = changeStream
	opened = true

	return startTs, nil
}

func (csr *ChangeStreamReader) String() string {
	return fmt.Sprintf("%s change stream reader", csr.readerType)
}

func extractTSFromChangeStreamResumeToken(resumeToken bson.Raw) (bson.Timestamp, error) {
	if len(resumeToken) == 0 {
		panic("internal error: resume token is empty but should never be")
	}

	// Change stream token is always a V1 keystring in the _data field
	tokenDataRV, err := resumeToken.LookupErr("_data")
	if err != nil {
		return bson.Timestamp{}, errors.Wrapf(err, "extracting %#q from resume token (%v)", "_data", resumeToken)
	}

	tokenData, err := mbson.CastRawValue[string](tokenDataRV)
	if err != nil {
		return bson.Timestamp{}, errors.Wrapf(err, "parsing resume token (%v)", resumeToken)
	}

	resumeTokenBson, err := keystring.KeystringToBson(keystring.V1, tokenData)
	if err != nil {
		return bson.Timestamp{}, err
	}
	// First element is the cluster time we want
	resumeTokenTime, ok := resumeTokenBson[0].Value.(bson.Timestamp)
	if !ok {
		return bson.Timestamp{}, errors.Errorf("resume token data's (%+v) first element is of type %T, not a timestamp", resumeTokenBson, resumeTokenBson[0].Value)
	}

	return resumeTokenTime, nil
}
