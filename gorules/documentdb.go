//go:build ruleguard
// +build ruleguard

package gorules

import "github.com/quasilyte/go-ruleguard/dsl"

func NoDirectGetClusterTimeFromSession(m dsl.Matcher) {
	m.Import("github.com/10gen/migration-verifier/internal/util")

	m.Match("util.GetClusterTimeFromSession($*_)").
		Where(!m.File().Name.Matches(`_test\.go$`) &&
			!m.File().PkgPath.Matches(`/internal/util$`)).
		Report("Use util.GetSessionTimestamp(sess, flavor) instead; DocumentDB never gossips $clusterTime.")
}

func NoBareStartSessionInVerifier(m dsl.Matcher) {
	m.Import("go.mongodb.org/mongo-driver/v2/mongo")

	m.Match("$client.StartSession()").
		Where(m["client"].Type.Is("*mongo.Client") &&
			!m.File().Name.Matches(`_test\.go$`) &&
			m.File().PkgPath.Matches(`/internal/verifier$`)).
		Report("Pass sessionOptsForFlavor(flavor) to StartSession() to disable causal consistency on DocumentDB.")
}

func NoDirectAfterClusterTimeInVerifier(m dsl.Matcher) {
	m.Import("go.mongodb.org/mongo-driver/v2/bson")

	m.Match(
		`bson.E{"afterClusterTime", $_}`,
		`bson.E{Key: "afterClusterTime", Value: $_}`,
		`bson.D{$*_, {"afterClusterTime", $_}, $*_}`,
		`bson.D{$*_, {Key: "afterClusterTime", Value: $_}, $*_}`,
		`bson.M{$*_, "afterClusterTime": $_, $*_}`,
	).
		Where(!m.File().Name.Matches(`_test\.go$`) &&
			m.File().PkgPath.Matches(`/internal/verifier$`)).
		Report("Use buildFindReadConcern(flavor, afterClusterTime) instead of constructing afterClusterTime directly; DocumentDB rejects afterClusterTime.")
}
