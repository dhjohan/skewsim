package run_test

import (
	"os"
	"testing"
	"time"
)

func removeAllWithRetry(t *testing.T, path string) {
	t.Helper()
	if path == "" {
		return
	}
	var err error
	for range 10 {
		err = os.RemoveAll(path)
		if err == nil {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Errorf("remove %s: %v", path, err)
}
