# Tests

Use testify to write all test assertions. When testing errors, prefer
ErrorIs() and ErrorAs() tests; only check ErrorContains() as a last
resort. Such tests should assume strings will be reworded in the future.
Make those tests resist spurious breakage by limiting ErrorContains()
tests to checking for specific keywords and partial phrases that are
likely to be preserved in whatever rewording (or translation) may happen.

Avoid using f-suffixed assertions when non-f-suffixed will do. For example,
don’t do require.Equalf(t, 10, val, "must equal %d", 10) because Equal()
can do that just fine.

Avoid the True() assertion when there’s a more detailed assertion
available. For example, instead of:
```
	docMM, ok := resp["docMismatches"].(map[string]any)
	suite.Require().True(ok, "docMismatches should be an object, got %T", resp["docMismatches"])
```
… use the TypeIs() assertion.

In tests, prefer t.Context() to context.Background().

When writing tests, don’t describe fixed bugs directly; instead describe
the intended behavior. For example, don’t say:
```
// This ensures that the wrapped-error bug is fixed.
```
Instead, say something like:
```
// This ensures proper handling of wrapped errors.
```

# General coding practices

When writing string literals that contain double quotes (especially in test
assertions), use backticks instead of regular quotes to avoid needing
backslash escaping. For example, use `` `user="alice"` `` instead of
`"user=\"alice\""`.

When creating interface implementations, write out a compile-time check like:
```
var _ interfaceName = implementation{}
```

Use `mslices.Of()` where useful to avoid cluttering the code with types.

Always use `contextplus` variants of cancel/timeout/deadline. Never use the
standard library’s functions; lint rejects them.

# DocumentDB compatibility

The following DocumentDB safeguards are enforced by `ruleguard` rules in
`gorules/documentdb.go` (`golangci-lint`):

- **Sessions**: Always pass `sessionOptsForFlavor(flavor)` to
  `client.StartSession(...)` in `internal/verifier` so causal consistency is
  disabled on DocumentDB (which rejects causal consistency with error 303 on
  subsequent operations/resumes).
- **Session timestamps**: Always call `util.GetSessionTimestamp(sess, flavor)`
  rather than `util.GetClusterTimeFromSession(sess)`. DocumentDB never gossips
  `$clusterTime`, so MongoDB reads `$clusterTime` while DocumentDB reads
  `sess.OperationTime()`.
- **Find readConcern**: Always construct find `readConcern` via
  `buildFindReadConcern(flavor, afterClusterTime)` instead of constructing
  `"afterClusterTime"` directly in `internal/verifier`; DocumentDB rejects
  `afterClusterTime`.

Additional DocumentDB invariants to preserve when modifying verifier code:

- **Partitioning**: DocumentDB uses `createPartitionTasksWithIndexWalk` (with
  `parent_task_id` and a `MaxKey` resume guard). Do not rely on `info.uuid`,
  `$sampleRate`, or `$bucketAuto` when the source is DocumentDB.
- **Query predicates**: `$expr` is supported on DocumentDB 4.0+ and used for
  type-preserving `_id` range bounds.
- **Change stream errors**: Error code 136 (`CappedPositionLost`) is
  intentionally excluded from `transientErrorCodes`; DocumentDB returns it when
  a change stream resume token ages out of retention, which is fatal.
- **Metadata/index comparison**: Collection options and index specs (including
  `text` and `2dsphere` engine-internal fields such as `v`, `ns`,
  `2dsphereIndexVersion`, `textIndexVersion`, and default `language_override`)
  are normalized via `normalizeCollectionOptionsForDocumentDB` and
  `normalizeIndexSpecsForDocumentDB`.
- **Read preference**: DocumentDB sources require `primary` readPreference
  because replica reads are only eventually consistent and cannot be pinned
  with `afterClusterTime`.
