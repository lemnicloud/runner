package agent

// client holds the credentials registration returned. Control traffic goes over gRPC.
type client struct {
	creds credentials
}

func newClient() *client {
	return &client{}
}
