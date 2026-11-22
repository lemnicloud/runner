module angelcloud/runner

go 1.27.3

require (
	angelcloud/backend v0.0.0
	github.com/creack/pty v1.1.24
	golang.org/x/sys v0.49.0
	google.golang.org/grpc v1.83.2
	google.golang.org/protobuf v1.36.11
)

require (
	github.com/klauspost/compress v1.20.5 // indirect
	golang.org/x/net v0.62.0 // indirect
	golang.org/x/oauth2 v0.37.0 // indirect
	golang.org/x/text v0.43.0 // indirect
	google.golang.org/genproto/googleapis/rpc v0.0.0-20260526163538-3dc84a4a5aaa // indirect
)

// The internal API types live in the backend repository, next door in the workspace.
replace angelcloud/backend => ../backend
