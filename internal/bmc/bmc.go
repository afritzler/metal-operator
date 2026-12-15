// SPDX-FileCopyrightText: 2024 Contributors to the IronCore project
// SPDX-License-Identifier: Apache-2.0

package bmc

import (
	"context"

	"github.com/stmcginnis/gofish/schemas"
	"k8s.io/apimachinery/pkg/api/resource"
)

type Manufacturer string

const (
	ManufacturerDell       Manufacturer = "Dell Inc."
	ManufacturerLenovo     Manufacturer = "Lenovo"
	ManufacturerHPE        Manufacturer = "HPE"
	ManufacturerSupermicro Manufacturer = "Supermicro"
)

// PowerController manages the power state of a system.
type PowerController interface {
	PowerOn(ctx context.Context, systemURI string) error
	PowerOff(ctx context.Context, systemURI string) error
	ForcePowerOff(ctx context.Context, systemURI string) error
	Reset(ctx context.Context, systemURI string, resetType schemas.ResetType) error
	WaitForServerPowerState(ctx context.Context, systemURI string, powerState schemas.PowerState) error
}

// BootController manages boot overrides and boot order for a system.
type BootController interface {
	SetBootOverride(ctx context.Context, systemURI string) error
	GetBootOrder(ctx context.Context, systemURI string) ([]string, error)
	SetBootOrder(ctx context.Context, systemURI string, order []string) error
}

// SystemInspector reads inventory information from the managed systems.
type SystemInspector interface {
	GetSystems(ctx context.Context) ([]Server, error)
	GetSystemInfo(ctx context.Context, systemURI string) (SystemInfo, error)
	GetProcessors(ctx context.Context, systemURI string) ([]Processor, error)
	GetStorages(ctx context.Context, systemURI string) ([]Storage, error)
	GetBiosVersion(ctx context.Context, systemURI string) (string, error)
}

// ManagerController interacts with the BMC's own Manager resource.
type ManagerController interface {
	GetManager(UUID string) (*schemas.Manager, error)
	DiscoverManager(ctx context.Context) (*schemas.Manager, error)
	ResetManager(ctx context.Context, UUID string, resetType schemas.ResetType) error
}

// IndicatorController controls the physical indicator (locator) LED on a system.
type IndicatorController interface {
	SetIndicatorLED(ctx context.Context, systemURI string, state schemas.IndicatorLED) error
}

// BMC is the client surface required by metal-operator discovery and Server
// reconciliation. Maintenance operations live in metal-maintenance-operator.
type BMC interface {
	PowerController
	BootController
	SystemInspector
	ManagerController
	IndicatorController
	Logout()
}

var (
	_ BMC = (*RedfishBaseBMC)(nil)
	_ BMC = (*RedfishLocalBMC)(nil)
	_ BMC = (*SupermicroRedfishBMC)(nil)
)

type Entity struct {
	// ID uniquely identifies the resource.
	ID string `json:"Id"`
	// Name is the name of the resource or array element.
	Name string `json:"name"`
}

type Server struct {
	UUID         string
	URI          string
	Model        string
	Manufacturer string
	PowerState   schemas.PowerState
	SerialNumber string
}

// Volume represents a storage volume.
type Volume struct {
	Entity
	// CapacityBytes specifies the capacity of the volume in bytes.
	SizeBytes int64 `json:"sizeBytes,omitempty"`
	// Status specifies the status of the volume.
	State schemas.State `json:"state,omitempty"`
	// RAIDType specifies the RAID type of the associated Volume.
	RAIDType schemas.RAIDType `json:"raidType,omitempty"`
	// VolumeUsage specifies the volume usage type for the Volume.
	VolumeUsage string `json:"volumeUsage,omitempty"`
}

// Drive represents a storage drive.
type Drive struct {
	Entity
	// MediaType specifies the storage device media type.
	MediaType string `json:"mediaType,omitempty"`
	// Type specifies the storage device type.
	Type schemas.FormFactor `json:"type,omitempty"`
	// SizeBytes specifies the storage device size in bytes.
	SizeBytes int64 `json:"sizeBytes,omitempty"`
	// Vendor specifies the vendor of the storage device.
	Vendor string `json:"vendor,omitempty"`
	// Model specifies the storage device model.
	Model string `json:"model,omitempty"`
	// State specifies the state of the storage device.
	State schemas.State `json:"state,omitempty"`
}

// Storage represents a storage resource.
type Storage struct {
	Entity
	// State specifies the state of the storage.
	State schemas.State `json:"state,omitempty"`
	// Drives is a collection of drives associated with this storage.
	Drives []Drive `json:"drives,omitempty"`
	// Volumes is a collection of volumes associated with this storage.
	Volumes []Volume `json:"volumes,omitempty"`
}

// Processor represents a processor in the system.
type Processor struct {
	// ID uniquely identifies the resource.
	ID string
	// Type specifies the type of processor.
	Type string
	// Architecture specifies the architecture of the processor.
	Architecture string
	// InstructionSet specifies the instruction set of the processor.
	InstructionSet string
	// Manufacturer specifies the manufacturer of the processor.
	Manufacturer string
	// Model specifies the model of the processor.
	Model string
	// MaxSpeedMHz specifies the maximum speed of the processor in MHz.
	MaxSpeedMHz int32
	// TotalCores specifies the total number of cores in the processor.
	TotalCores int32
	// TotalThreads specifies the total number of threads in the processor.
	TotalThreads int32
}

// SystemInfo represents basic information about the system.
type SystemInfo struct {
	Manufacturer      string
	Model             string
	Status            schemas.Status
	PowerState        schemas.PowerState
	TotalSystemMemory resource.Quantity
	SystemURI         string
	SystemUUID        string
	SystemInfo        string
	SerialNumber      string
	SKU               string
	IndicatorLED      string
}
