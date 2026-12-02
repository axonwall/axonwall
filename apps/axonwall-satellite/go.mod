module github.com/axonwall/axonwall/apps/axonwall-satellite

// Audit D10: was `go 1.24.4` (support ended 2026-02-10). Bumped to match
// the other Go modules (axonwalld, axonwall-console: go 1.26.0) and the CI
// toolchain (setup-go 1.26.x). Go supports only the two most recent majors.
go 1.26.0

require github.com/gorilla/websocket v1.5.3
