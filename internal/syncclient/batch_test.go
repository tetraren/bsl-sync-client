package syncclient

import (
	"reflect"
	"testing"
)

func TestUploadGroupLimits(t *testing.T) {
	for _, test := range []struct {
		name  string
		count int
		size  int64
		plan  plan
		want  []int
	}{
		{"count", 129, 1, plan{BatchUpload: true}, []int{128, 1}},
		{"legacy decoded size", 65, legacyBatchFileSize, plan{BatchUpload: true}, []int{64, 1}},
		{"legacy file limit", 2, legacyBatchFileSize + 1, plan{BatchUpload: true}, []int{1, 1}},
		{"advertised size", 5, maxBatchFileSize, plan{BatchUpload: true, BatchMaxFileBytes: maxBatchFileSize}, []int{4, 1}},
		{"lower advertised size", 2, 32 << 10, plan{BatchUpload: true, BatchMaxFileBytes: 16 << 10}, []int{1, 1}},
		{"local limit", 2, maxBatchFileSize + 1, plan{BatchUpload: true, BatchMaxFileBytes: 2 << 20}, []int{1, 1}},
		{"disabled", 2, 1, plan{BatchMaxFileBytes: maxBatchFileSize}, []int{1, 1}},
	} {
		t.Run(test.name, func(t *testing.T) {
			files := make([]batchChange, test.count)
			for i := range files {
				files[i].Size = test.size
			}
			var sizes []int
			for _, group := range uploadGroups(files, test.plan) {
				sizes = append(sizes, len(group))
			}
			if !reflect.DeepEqual(sizes, test.want) {
				t.Fatalf("group counts = %v, want %v", sizes, test.want)
			}
		})
	}
}
