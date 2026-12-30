package config

import (
	"encoding/json"
	"os"
	"reflect"
	"testing"
	"time"
)

func TestDurationUnmarshal(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		json    string
		want    time.Duration
		wantErr bool
	}{
		{name: "duration string", json: `"30s"`, want: 30 * time.Second},
		{name: "minutes", json: `"1m30s"`, want: 90 * time.Second},
		{name: "null is unset", json: `null`, want: 0},
		// A bare number reads as seconds to most people but decodes as
		// nanoseconds, so it is rejected rather than silently misapplied.
		{name: "bare number rejected", json: `30000000000`, wantErr: true},
		{name: "zero number rejected", json: `0`, wantErr: true},
		{name: "bad string", json: `"soon"`, wantErr: true},
		{name: "bad type", json: `true`, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var got Duration
			err := json.Unmarshal([]byte(tt.json), &got)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("Unmarshal(%s) = %v, want error", tt.json, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("Unmarshal(%s): %v", tt.json, err)
			}
			if time.Duration(got) != tt.want {
				t.Errorf("Unmarshal(%s) = %v, want %v", tt.json, time.Duration(got), tt.want)
			}
		})
	}
}

// Exercise the external JSON contract independently of Go field names.
// Decode before applying defaults so inherited options do not mask missing keys.
func TestConfigJSONRoundTrip(t *testing.T) {
	t.Parallel()
	input, err := os.ReadFile("testdata/full.json")
	if err != nil {
		t.Fatal(err)
	}
	var cfg Config
	if err := json.Unmarshal(input, &cfg); err != nil {
		t.Fatal(err)
	}
	if err := validateConfig(&cfg); err != nil {
		t.Fatal(err)
	}
	output, err := json.Marshal(&cfg)
	if err != nil {
		t.Fatal(err)
	}
	var got, want any
	if err := json.Unmarshal(input, &want); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(output, &got); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("configuration changed during JSON round trip\ngot  %s\nwant %s", output, input)
	}
}
