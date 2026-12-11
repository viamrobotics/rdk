package cli

import (
	"encoding/json"
	"os"
	"strings"
	"testing"

	"go.mongodb.org/mongo-driver/bson"
	"go.viam.com/test"
)

var (
	mqlString = `[
		{"$match": { "component_name": "dragino" }},
		{"$group": {
			"_id": "$part_id",
			"count": { "$sum": 1 }, // a comment just for fun
			"avgTemp": { "$avg": "$data.readings.TempC_SHT" },
			"avgHum": { "$avg": "$data.readings.Hum_SHT" }
		}},
	]`
	mqlBSON = []bson.M{
		{"$match": bson.M{"component_name": "dragino"}},
		{"$group": bson.M{
			"_id":     "$part_id",
			"count":   bson.M{"$sum": 1},
			"avgTemp": bson.M{"$avg": "$data.readings.TempC_SHT"},
			"avgHum":  bson.M{"$avg": "$data.readings.Hum_SHT"},
		}},
	}
)

func TestParseMQL(t *testing.T) {
	testCases := map[string]struct {
		mqlString     string
		mqlFile       string
		expectedError bool
		expectedBSON  []bson.M
	}{
		"valid MQL string": {
			mqlString:     mqlString,
			mqlFile:       "",
			expectedError: false,
			expectedBSON:  mqlBSON,
		},
		"valid MQL file": {
			mqlString:     "",
			mqlFile:       createTempMQLFile(t, mqlString),
			expectedError: false,
			expectedBSON:  mqlBSON,
		},
		"empty string and file": {
			mqlString:     "",
			mqlFile:       "",
			expectedError: true,
		},
		"both string and file provided": {
			mqlString:     mqlString,
			mqlFile:       createTempMQLFile(t, mqlString),
			expectedError: true,
		},
		"invalid MQL JSON string": {
			mqlString:     `[{"$match": {"component_name": "dragino"`, // missing closing brackets
			mqlFile:       "",
			expectedError: true,
		},
		"invalid MQL JSON file": {
			mqlString:     "",
			mqlFile:       createTempMQLFile(t, `[{"$match": {"component_name": "dragino"`), // missing closing brackets
			expectedError: true,
		},
		"invalid MQL file path": {
			mqlString:     "",
			mqlFile:       "invalid/path/to/mql.json",
			expectedError: true,
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			if tc.mqlFile != "" {
				defer os.Remove(tc.mqlFile)
			}

			mqlBytes, err := parseMQL(tc.mqlString, tc.mqlFile)
			if tc.expectedError {
				test.That(t, err, test.ShouldNotBeNil)
				return
			}
			test.That(t, err, test.ShouldBeNil)

			for i, bsonBytes := range mqlBytes {
				var bsonM bson.M
				err = bson.Unmarshal(bsonBytes, &bsonM)
				test.That(t, err, test.ShouldBeNil)
				testBSONResemble(t, bsonM, tc.expectedBSON[i])
			}
		})
	}
}

// testBSONResemble compares two bson.M objects and asserts that they are equal.
func testBSONResemble(t *testing.T, actual, expected bson.M) {
	t.Helper()

	actualJSON, err := json.Marshal(actual)
	test.That(t, err, test.ShouldBeNil)

	expectedJSON, err := json.Marshal(expected)
	test.That(t, err, test.ShouldBeNil)

	test.That(t, string(actualJSON), test.ShouldEqualJSON, string(expectedJSON))
}

func createTempMQLFile(t *testing.T, mql string) string {
	t.Helper()

	f, err := os.CreateTemp(t.TempDir(), "mql.json")
	test.That(t, err, test.ShouldBeNil)

	_, err = f.WriteString(mql)
	test.That(t, err, test.ShouldBeNil)
	err = f.Close()
	test.That(t, err, test.ShouldBeNil)

	return f.Name()
}

func TestMQLJSON(t *testing.T) {
	// expectedJSON is a vanilla JSON representation of the MQL string.
	expectedJSON := `[{"$match":{"component_name":"dragino"}},
		{"$group":{"_id":"$part_id","count":{"$sum":1},
			"avgTemp":{"$avg":"$data.readings.TempC_SHT"},
			"avgHum":{"$avg":"$data.readings.Hum_SHT"}}}]`

	bsonBytes := make([][]byte, len(mqlBSON))
	var err error
	for i, bsonDoc := range mqlBSON {
		bsonBytes[i], err = bson.Marshal(bsonDoc)
		if err != nil {
			break
		}
	}
	json, err := mqlJSON(bsonBytes)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, json, test.ShouldEqualJSON, expectedJSON)
}

// Key order is the priority of a multi-key $sort. A map shuffles it on only some runs, so repeat.
func TestParseMQLKeepsKeyOrder(t *testing.T) {
	mql := `[
		{$sort: {z: 1, a: -1, m: 1, b: 1, y: 1, c: 1}},
		// a comment between stages
		{$project: {_id: 0, "q": "$x", p: {$concat: ["$a", "$b"]}, o: null,
			// a comment between members
			n: [{k2: 1, k1: 2}]}},
	]`
	expected := []bson.D{
		{{Key: "$sort", Value: bson.D{
			{Key: "z", Value: 1.0},
			{Key: "a", Value: -1.0},
			{Key: "m", Value: 1.0},
			{Key: "b", Value: 1.0},
			{Key: "y", Value: 1.0},
			{Key: "c", Value: 1.0},
		}}},
		{{Key: "$project", Value: bson.D{
			{Key: "_id", Value: 0.0},
			{Key: "q", Value: "$x"},
			{Key: "p", Value: bson.D{{Key: "$concat", Value: bson.A{"$a", "$b"}}}},
			{Key: "o", Value: nil},
			{Key: "n", Value: bson.A{bson.D{{Key: "k2", Value: 1.0}, {Key: "k1", Value: 2.0}}}},
		}}},
	}
	for range 20 {
		stages, err := parseMQL(mql, "")
		test.That(t, err, test.ShouldBeNil)
		test.That(t, stages, test.ShouldHaveLength, len(expected))
		for i, stage := range stages {
			want, err := bson.Marshal(expected[i])
			test.That(t, err, test.ShouldBeNil)
			test.That(t, bson.Raw(stage).String(), test.ShouldEqual, bson.Raw(want).String())
		}
	}

	_, err := parseMQL(`[{$match: {}}, 5]`, "")
	test.That(t, err, test.ShouldNotBeNil)

	_, err = parseMQL(`[{$match: {a: 1}}][{$limit: 1}]`, "")
	test.That(t, err, test.ShouldNotBeNil)
}

func TestMQLJSONKeepsKeyOrder(t *testing.T) {
	stage, err := bson.Marshal(bson.D{{Key: "$sort", Value: bson.D{
		{Key: "z", Value: 1}, {Key: "a", Value: 1}, {Key: "m", Value: 1}, {Key: "b", Value: 1},
	}}})
	test.That(t, err, test.ShouldBeNil)
	for range 20 {
		out, err := mqlJSON([][]byte{stage})
		test.That(t, err, test.ShouldBeNil)
		var stages []map[string]json.RawMessage
		test.That(t, json.Unmarshal([]byte(out), &stages), test.ShouldBeNil)
		test.That(t, strings.Join(strings.Fields(string(stages[0]["$sort"])), ""), test.ShouldEqual, `{"z":1,"a":1,"m":1,"b":1}`)
	}
}
