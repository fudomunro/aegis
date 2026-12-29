package core

import (
	"testing"
	"time"

	"github.com/fudomunro/aegis/internal/syncjobs"
)

func TestResolveSyncOpRetention(t *testing.T) {
	tests := []struct {
		name    string
		flagVal int
		flagSet bool
		envVal  string
		want    time.Duration
		wantErr bool
	}{
		{
			name:    "default when unset",
			flagVal: 30,
			flagSet: false,
			envVal:  "",
			want:    syncjobs.DefaultSyncOpRetention,
		},
		{
			name:    "env fallback when flag unset",
			flagVal: 30,
			flagSet: false,
			envVal:  "14",
			want:    14 * 24 * time.Hour,
		},
		{
			name:    "explicit flag overrides env",
			flagVal: 90,
			flagSet: true,
			envVal:  "14",
			want:    90 * 24 * time.Hour,
		},
		{
			name:    "invalid non-positive explicit flag",
			flagVal: 0,
			flagSet: true,
			envVal:  "",
			wantErr: true,
		},
		{
			name:    "invalid env non-integer",
			flagVal: 30,
			flagSet: false,
			envVal:  "abc",
			wantErr: true,
		},
		{
			name:    "invalid env zero",
			flagVal: 30,
			flagSet: false,
			envVal:  "0",
			wantErr: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := resolveSyncOpRetention(tc.flagVal, tc.flagSet, tc.envVal)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got %v", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tc.want {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}
}

func TestResolveSyncTombstoneRetention(t *testing.T) {
	tests := []struct {
		name    string
		flagVal int
		flagSet bool
		envVal  string
		want    time.Duration
		wantErr bool
	}{
		{
			name:    "default when unset",
			flagVal: 30,
			flagSet: false,
			envVal:  "",
			want:    syncjobs.DefaultTombstoneRetention,
		},
		{
			name:    "env fallback when flag unset",
			flagVal: 30,
			flagSet: false,
			envVal:  "45",
			want:    45 * 24 * time.Hour,
		},
		{
			name:    "explicit flag overrides env",
			flagVal: 60,
			flagSet: true,
			envVal:  "14",
			want:    60 * 24 * time.Hour,
		},
		{
			name:    "invalid non-positive flag",
			flagVal: -5,
			flagSet: true,
			envVal:  "",
			wantErr: true,
		},
		{
			name:    "invalid env string",
			flagVal: 30,
			flagSet: false,
			envVal:  "nope",
			wantErr: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := resolveSyncTombstoneRetention(tc.flagVal, tc.flagSet, tc.envVal)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got %v", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tc.want {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}
}
