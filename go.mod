module angelcloud/runner

go 1.27.3

require (
	angelcloud/backend v0.0.0
	github.com/coder/websocket v1.8.15
	github.com/creack/pty v1.1.24
	golang.org/x/sys v0.49.0
)

// The internal API types live in the backend repository, next door in the workspace.
replace angelcloud/backend => ../backend
