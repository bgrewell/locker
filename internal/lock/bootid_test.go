package lock

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
)

func TestReadBootID(t *testing.T) {
	if _, err := os.Stat(BootIDPath); err != nil {
		t.Skipf("%s unavailable: %v", BootIDPath, err)
	}
	first, err := ReadBootID()
	if err != nil {
		t.Fatalf("ReadBootID() error = %v", err)
	}
	if first == "" || strings.ContainsAny(first, " \n") {
		t.Errorf("ReadBootID() = %q, want a trimmed non-empty ID", first)
	}
	second, err := ReadBootID()
	if err != nil {
		t.Fatalf("ReadBootID() second call error = %v", err)
	}
	if first != second {
		t.Errorf("ReadBootID() = %q then %q, want a stable ID", first, second)
	}
}

func TestBootIDJSON(t *testing.T) {
	tests := []struct {
		name     string
		lf       LockFile
		wantJSON bool
	}{
		{name: "omitted when empty", lf: LockFile{User: "alice"}},
		{name: "present when set", lf: LockFile{User: "alice", BootID: "abc"}, wantJSON: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			data, err := json.Marshal(tt.lf)
			if err != nil {
				t.Fatalf("Marshal() error = %v", err)
			}
			if got := strings.Contains(string(data), `"boot_id"`); got != tt.wantJSON {
				t.Errorf("JSON %s has boot_id = %v, want %v", data, got, tt.wantJSON)
			}
			var back LockFile
			if err := json.Unmarshal(data, &back); err != nil {
				t.Fatalf("Unmarshal() error = %v", err)
			}
			if back.BootID != tt.lf.BootID {
				t.Errorf("round trip BootID = %q, want %q", back.BootID, tt.lf.BootID)
			}
		})
	}
}
