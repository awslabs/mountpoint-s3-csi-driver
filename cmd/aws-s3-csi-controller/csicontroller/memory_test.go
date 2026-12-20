package csicontroller

import (
	"testing"

	"github.com/awslabs/mountpoint-s3-csi-driver/pkg/util/testutil/assert"
)

func TestMemoryLimit(t *testing.T) {
	tests := []struct {
		name                 string
		goMemLimit           string
		containerMemoryLimit string
		wantLimit            int64
		wantOK               bool
	}{
		{"container limit set", "", "1073741824", 966367641, true},
		{"GOMEMLIMIT set", "500MiB", "1073741824", 0, false},
		{"no container limit", "", "", 0, false},
		{"invalid container limit", "", "1Gi", 0, false},
		{"zero container limit", "", "0", 0, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			limit, ok := memoryLimit(tt.goMemLimit, tt.containerMemoryLimit)
			assert.Equals(t, tt.wantOK, ok)
			assert.Equals(t, tt.wantLimit, limit)
		})
	}
}
