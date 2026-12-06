package brief

import "os"

// yieldRequested checks a worker-owned marker between complete requests. It
// never reads marker contents or interrupts an in-flight response/store write.
func yieldRequested(path string) bool {
	if path == "" {
		return false
	}
	_, err := os.Stat(path)
	return err == nil
}
