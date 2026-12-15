package main

import (
	"github.com/nizamial09/ceph-declarative/internal/resources"
	"github.com/nizamial09/ceph-declarative/internal/resources/rgw"
)

// resourceRegistry builds the application's resource-provider registry. It lives here in the
// command (the composition root) rather than in internal/resources so that protocol
// sub-packages can import the generic resources boundary without an import cycle
// (resources -> rgw -> resources). New providers are wired in here and nowhere else.
func resourceRegistry() *resources.Registry {
	return resources.NewRegistry(
		rgw.New(),
	)
}
