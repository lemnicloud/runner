package agent

import (
	"testing"

	runnerv1 "angelcloud/backend/api/runner/v1"
)

func TestStreamsBody(t *testing.T) {
	for _, c := range []struct {
		op   *runnerv1.FileOperation
		want bool
	}{
		{&runnerv1.FileOperation{Op: runnerv1.FileOp_FILE_OP_UPLOAD}, true},
		{&runnerv1.FileOperation{Op: runnerv1.FileOp_FILE_OP_PART, UploadId: "u", PartNumber: 1}, true},
		{&runnerv1.FileOperation{Op: runnerv1.FileOp_FILE_OP_PART, Destination: "key", UploadId: "u", PartNumber: 1}, false}, // part-copy
		{&runnerv1.FileOperation{Op: runnerv1.FileOp_FILE_OP_DOWNLOAD}, false},
		{&runnerv1.FileOperation{Op: runnerv1.FileOp_FILE_OP_COMPLETE}, false},
	} {
		if got := streamsBody(c.op); got != c.want {
			t.Errorf("%v (destination %q) = %v, want %v", c.op.GetOp(), c.op.GetDestination(), got, c.want)
		}
	}
}
