// SPDX-FileCopyrightText: 2024 Contributors to the IronCore project
// SPDX-License-Identifier: Apache-2.0

package move

import "sigs.k8s.io/controller-runtime/pkg/client"

type Clients struct {
	Source client.Client
	Target client.Client
}
