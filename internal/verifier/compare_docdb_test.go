package verifier

import (
	"testing"

	"github.com/10gen/migration-verifier/internal/util"
	"github.com/stretchr/testify/assert"
	"go.mongodb.org/mongo-driver/v2/bson"
)

func TestBuildFindReadConcern(t *testing.T) {
	t.Parallel()

	ts := bson.Timestamp{T: 1700000000, I: 42}

	for _, curTest := range []struct {
		name     string
		flavor   util.Flavor
		ts       bson.Timestamp
		expected bson.D
	}{
		{
			name:     "DocumentDB omits afterClusterTime",
			flavor:   util.FlavorDocumentDB,
			ts:       ts,
			expected: bson.D{{"level", "majority"}},
		},
		{
			name:   "MongoDB includes afterClusterTime",
			flavor: util.FlavorMongoDB,
			ts:     ts,
			expected: bson.D{
				{"level", "majority"},
				{"afterClusterTime", ts},
			},
		},
		{
			name:   "empty flavor defaults to MongoDB readConcern",
			flavor: "",
			ts:     ts,
			expected: bson.D{
				{"level", "majority"},
				{"afterClusterTime", ts},
			},
		},
	} {
		t.Run(curTest.name, func(t *testing.T) {
			t.Parallel()

			got := buildFindReadConcern(curTest.flavor, curTest.ts)
			assert.Equal(t, curTest.expected, got)
		})
	}
}
