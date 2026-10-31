module angelcloud/runner

go 1.27.3

require angelcloud/backend v0.0.0

// The internal API types live in the backend repository, next door in the workspace.
replace angelcloud/backend => ../backend
