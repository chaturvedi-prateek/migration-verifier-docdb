package verifier

import (
	"context"

	"github.com/10gen/migration-verifier/internal/util"
	"github.com/mongodb-labs/migration-tools/mongotools"
	"github.com/pkg/errors"
	"github.com/samber/lo"
	"go.mongodb.org/mongo-driver/v2/x/mongo/driver/connstring"
)

// PrepareSourceURI applies MongoDB-only URI defaults only when MongoDB is
// already known. Auto-detected and DocumentDB sources retain topology
// discovery because direct routing can fall back from the primary to an
// eventually-consistent DocumentDB replica.
func PrepareSourceURI(uri string, flavor util.Flavor) (string, error) {
	if flavor.IsDocumentDB() {
		if err := checkDocumentDBPrimaryRouting(uri); err != nil {
			return "", err
		}

		return uri, nil
	}

	if flavor == util.FlavorAuto {
		return uri, nil
	}

	_, prepared, err := mongotools.MaybeAddDirectConnection(uri)
	if err != nil {
		return "", errors.Wrap(err, "parsing source connection string")
	}

	return prepared, nil
}

func (verifier *Verifier) SetSrcURI(ctx context.Context, uri string) error {
	client, clientOpts, err := verifier.getClient(ctx, uri, verifier.readPreference, "source")
	if err != nil {
		return errors.Wrapf(err, "connect to source")
	}

	verifier.srcClient = client

	verifier.srcURI = uri

	verifier.logger.Debug().
		Msg("Reading source’s cluster info.")

	clusterInfo, err := util.GetClusterInfoWithFlavor(
		ctx,
		verifier.logger,
		verifier.srcClient,
		verifier.srcFlavor,
	)
	if err != nil {
		return errors.Wrap(err, "failed to read source cluster info")
	}

	verifier.logger.Info().
		Any("clusterInfo", clusterInfo).
		Msg("Found source’s cluster info.")

	verifier.srcClusterInfo = &clusterInfo

	if clusterInfo.Flavor.IsDocumentDB() {
		verifier.logger.Info().
			Msg("Source is Amazon DocumentDB. MongoDB-only features will be disabled.")

		// DocumentDB has no gossiped cluster time, so the verifier can’t pin
		// reads with afterClusterTime and instead depends on primary reads
		// being read-after-write consistent.
		if err := checkDocumentDBReadPreference(verifier.readPreferenceMode); err != nil {
			return err
		}
		if err := checkDocumentDBPrimaryRouting(uri); err != nil {
			return err
		}
	}

	if clusterInfo.VersionArray[0] < 5 && clusterInfo.Topology == util.TopologySharded {
		err := RefreshSrcMongosInstances(
			ctx,
			verifier.logger,
			clientOpts,
		)

		if err != nil {
			return errors.Wrap(
				err,
				"failed to refresh source mongos instances",
			)
		}
	}

	if !isVersionSupported(clusterInfo.VersionArray) {
		return errors.Errorf("unsupported source version: %v", clusterInfo.VersionArray)
	}

	return checkURIAgainstServerVersion(uri, clusterInfo)
}

func isVersionSupported(version []int) bool {
	return version[0] >= 4
}

func (verifier *Verifier) SetDstURI(ctx context.Context, uri string) error {
	client, clientOpts, err := verifier.getClient(ctx, uri, verifier.readPreference, "destination")
	if err != nil {
		return errors.Wrapf(err, "connect to destination")
	}

	verifier.dstClient = client

	verifier.logger.Debug().
		Msg("Reading destination’s cluster info.")

	clusterInfo, err := util.GetClusterInfo(ctx, verifier.logger, verifier.dstClient)
	if err != nil {
		return errors.Wrap(err, "failed to read destination cluster info")
	}

	verifier.logger.Info().
		Any("clusterInfo", clusterInfo).
		Msg("Found destination’s cluster info.")

	if !isVersionSupported(clusterInfo.VersionArray) {
		return errors.Errorf("unsupported destination version: %v", clusterInfo.VersionArray)
	}

	verifier.dstClusterInfo = &clusterInfo

	if clusterInfo.VersionArray[0] < 5 && clusterInfo.Topology == util.TopologySharded {
		err := RefreshDstMongosInstances(
			ctx,
			verifier.logger,
			clientOpts,
		)

		if err != nil {
			return errors.Wrap(
				err,
				"failed to refresh destination mongos instances",
			)
		}
	}

	return checkURIAgainstServerVersion(uri, clusterInfo)
}

func checkURIAgainstServerVersion(uri string, bi util.ClusterInfo) error {
	if bi.VersionArray[0] >= 5 {
		return nil
	}

	cs, err := connstring.ParseAndValidate(uri)

	if err != nil {
		return errors.Wrap(err, "failed to parse and validate connection string")
	}

	lo.Assert(
		cs != nil,
		"parsed and validated connection string must not be nil",
	)

	// migration-verifier disallows SRV strings for pre-v5 clusters for the
	// same reason as mongosync’s embedded verifier: mongoses can be added
	// dynamically, which means they could avoid the critical router-flush that
	// SERVER-32198 necessitates for pre-v5 clusters.
	if cs.Scheme == connstring.SchemeMongoDBSRV {
		return errors.Errorf(
			"SRV connection string is forbidden for pre-v5 clusters",
		)
	}

	return nil
}
