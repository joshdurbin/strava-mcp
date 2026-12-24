package temporal

import (
	"fmt"

	sdkclient "go.temporal.io/sdk/client"
)

// ClientConfig describes how to reach the Temporal frontend.
type ClientConfig struct {
	Address   string
	Namespace string
}

// Connect dials the Temporal service.
func Connect(cfg ClientConfig) (sdkclient.Client, error) {
	if cfg.Address == "" {
		return nil, fmt.Errorf("temporal address is required")
	}
	namespace := cfg.Namespace
	if namespace == "" {
		namespace = "default"
	}
	return sdkclient.Dial(sdkclient.Options{
		HostPort:  cfg.Address,
		Namespace: namespace,
	})
}
