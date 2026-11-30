// SPDX-FileCopyrightText: 2026 Contributors to the IronCore project
// SPDX-License-Identifier: Apache-2.0

package bmc

import (
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

func TestBMC(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "BMC Suite")
}
