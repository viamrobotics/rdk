package grpc

import "os"

// Diagnostic only (RSDK-14634): enable pion ICE tracing on Windows CI.
func init() {
	os.Setenv("PION_LOG_TRACE", "ice,pc")
}
