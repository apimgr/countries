package mode

import "testing"

func TestAppModeAPI(t *testing.T) {
	defer resetMode(t)
	if err := SetAppMode("development"); err != nil {
		t.Fatal(err)
	}
	if got := GetAppMode(); got != Development {
		t.Fatalf("GetAppMode() = %q, want %q", got, Development)
	}
	if !IsAppModeDev() {
		t.Fatal("IsAppModeDev() = false for development mode")
	}
	if got := GetAppModeString(); got != "development" {
		t.Fatalf("GetAppModeString() = %q, want development", got)
	}
	SetDebugEnabled(true)
	if got := GetAppModeString(); got != "development [debugging]" {
		t.Fatalf("GetAppModeString() with debugging = %q, want development [debugging]", got)
	}
}
