package applecontainer

import (
	"reflect"
	"testing"

	"github.com/sifatulrabbi/myrunner/internal/vmruntime"
)

func TestLeftoversAreOnlyContainersCarryingTheMyrunnerLabel(t *testing.T) {
	listJSON := []byte(`[
		{"status": {"state": "running"}, "configuration": {"id": "job-a", "labels": {"myrunner": "ephemeral-runner"}}},
		{"status": {"state": "stopped"}, "configuration": {"id": "someone-elses", "labels": {}}},
		{"status": {"state": "stopped"}, "configuration": {"id": "job-b", "labels": {"myrunner": "ephemeral-runner", "other": "x"}}},
		{"status": {"state": "running"}, "configuration": {"id": "unlabelled"}}
	]`)

	got, err := parseLeftovers(listJSON)
	if err != nil {
		t.Fatal(err)
	}

	want := []vmruntime.VM{{Name: "job-a"}, {Name: "job-b"}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestLeftoversFromAnEmptyRuntimeIsEmpty(t *testing.T) {
	got, err := parseLeftovers([]byte(`[]`))
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 {
		t.Fatalf("got %v, want none", got)
	}
}
