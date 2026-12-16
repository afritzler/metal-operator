// SPDX-FileCopyrightText: 2024 Contributors to the IronCore project
// SPDX-License-Identifier: Apache-2.0

package bmc

import "context"

// RedfishLocalBMC provides the standard metal-operator BMC operations against
// the local Redfish mock server.
type RedfishLocalBMC struct {
	*RedfishBaseBMC
}

// NewRedfishLocalBMCClient creates a new RedfishLocalBMC with the given connection details.
// Authentication is validated by the mock HTTP server via the standard Basic Auth header.
func NewRedfishLocalBMCClient(ctx context.Context, options Options) (BMC, error) {
	base, err := newRedfishBaseBMCClient(ctx, options)
	if err != nil {
		return nil, err
	}
	return &RedfishLocalBMC{RedfishBaseBMC: base}, nil
}
