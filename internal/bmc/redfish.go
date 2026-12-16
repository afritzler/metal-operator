// SPDX-FileCopyrightText: 2024 Contributors to the IronCore project
// SPDX-License-Identifier: Apache-2.0

package bmc

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/stmcginnis/gofish"
	"github.com/stmcginnis/gofish/schemas"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/util/wait"

	ctrl "sigs.k8s.io/controller-runtime"
)

// RedfishBaseBMC implements the standard Redfish operations required by metal-operator.

const (
	// DefaultResourcePollingInterval is the default interval for polling resources.
	DefaultResourcePollingInterval = 30 * time.Second
	// DefaultResourcePollingTimeout is the default timeout for polling resources.
	DefaultResourcePollingTimeout = 5 * time.Minute
	// DefaultPowerPollingInterval is the default interval for polling power state.
	DefaultPowerPollingInterval = 30 * time.Second
	// DefaultPowerPollingTimeout is the default timeout for polling power state.
	DefaultPowerPollingTimeout = 5 * time.Minute
)

func clampInt32(value int) int32 {
	return int32(min(max(value, math.MinInt32), math.MaxInt32))
}

func clampUintToInt64(value uint) int64 {
	return int64(min(uint64(value), uint64(math.MaxInt64)))
}

// Options contain the options for the BMC redfish client.
type Options struct {
	Endpoint string
	Username string
	Password string

	InsecureTLS bool

	ResourcePollingInterval time.Duration
	ResourcePollingTimeout  time.Duration
	PowerPollingInterval    time.Duration
	PowerPollingTimeout     time.Duration

	// SessionCache enables Redfish session token caching when non-nil.
	// Created by the manager at startup and shared across all controllers.
	SessionCache *SessionCache
}

// RedfishBaseBMC is the base implementation of the BMC interface for Redfish.
// Vendor-specific structs embed this and override methods as needed.
type RedfishBaseBMC struct {
	client       *gofish.APIClient
	options      Options
	manufacturer string
}

func newRedfishBaseBMCClient(ctx context.Context, options Options) (*RedfishBaseBMC, error) {
	var client *gofish.APIClient
	var err error

	if options.SessionCache != nil {
		session, sessionErr := options.SessionCache.GetOrCreate(ctx, options)
		if sessionErr != nil {
			return nil, sessionErr
		}
		client, err = gofish.ConnectContext(ctx, gofish.ClientConfig{
			Endpoint: options.Endpoint,
			Session:  session,
			Insecure: options.InsecureTLS,
		})
	} else {
		client, err = gofish.ConnectContext(ctx, gofish.ClientConfig{
			Endpoint:  options.Endpoint,
			Username:  options.Username,
			Password:  options.Password,
			Insecure:  options.InsecureTLS,
			BasicAuth: true,
		})
	}
	if err != nil {
		return nil, err
	}

	bmc := &RedfishBaseBMC{client: client}
	if options.ResourcePollingInterval == 0 {
		options.ResourcePollingInterval = DefaultResourcePollingInterval
	}
	if options.ResourcePollingTimeout == 0 {
		options.ResourcePollingTimeout = DefaultResourcePollingTimeout
	}
	if options.PowerPollingInterval == 0 {
		options.PowerPollingInterval = DefaultPowerPollingInterval
	}
	if options.PowerPollingTimeout == 0 {
		options.PowerPollingTimeout = DefaultPowerPollingTimeout
	}
	bmc.options = options

	return bmc, nil
}

// NewRedfishBMCClient connects to a Redfish endpoint and returns the standard
// client, or the Supermicro implementation when that vendor is detected.
func NewRedfishBMCClient(ctx context.Context, options Options) (BMC, error) {
	base, err := newRedfishBaseBMCClient(ctx, options)
	if err != nil {
		return nil, err
	}

	manufacturer, err := base.getSystemManufacturer()
	if err != nil {
		// Preserve endpoint discovery when no Systems are exposed yet, while
		// propagating authentication failures for session-cache recovery.
		if IsSessionExpiredError(err) {
			return nil, err
		}
		return base, nil
	}
	base.manufacturer = manufacturer

	if Manufacturer(manufacturer) == ManufacturerSupermicro {
		return &SupermicroRedfishBMC{RedfishBaseBMC: base}, nil
	}
	return base, nil
}

// Client returns the underlying gofish API client. External vendor
// implementations that embed *RedfishBaseBMC use this to perform OEM-specific
// HTTP requests without re-establishing the connection.
func (r *RedfishBaseBMC) Client() *gofish.APIClient {
	return r.client
}

// Manufacturer returns the manufacturer detected during connect, or the empty
// string when detection failed (for example because no Systems were exposed
// during endpoint discovery).
func (r *RedfishBaseBMC) Manufacturer() Manufacturer {
	return Manufacturer(r.manufacturer)
}

// Logout closes the BMC client connection. When session caching is enabled
// the session is owned by the cache, so Logout only closes idle connections.
func (r *RedfishBaseBMC) Logout() {
	if r.client == nil {
		return
	}
	if r.options.SessionCache != nil {
		r.client.HTTPClient.CloseIdleConnections()
		return
	}
	r.client.Logout()
}

// PowerOn powers on the system using Redfish.
func (r *RedfishBaseBMC) PowerOn(ctx context.Context, systemURI string) error {
	system, err := r.getSystemFromUri(ctx, systemURI)
	if err != nil {
		return fmt.Errorf("failed to get systems: %w", err)
	}

	powerState := system.PowerState
	if powerState != schemas.OnPowerState {
		if _, err := system.Reset(schemas.OnResetType); err != nil {
			return fmt.Errorf("failed to reset system to power on state: %w", err)
		}
	}
	return nil
}

// PowerOff gracefully shuts down the system using Redfish.
func (r *RedfishBaseBMC) PowerOff(ctx context.Context, systemURI string) error {
	system, err := r.getSystemFromUri(ctx, systemURI)
	if err != nil {
		return fmt.Errorf("failed to get systems: %w", err)
	}
	if _, err := system.Reset(schemas.GracefulShutdownResetType); err != nil {
		return fmt.Errorf("failed to reset system to power off state: %w", err)
	}
	return nil
}

// ForcePowerOff powers off the system using Redfish.
func (r *RedfishBaseBMC) ForcePowerOff(ctx context.Context, systemURI string) error {
	system, err := r.getSystemFromUri(ctx, systemURI)
	if err != nil {
		return fmt.Errorf("failed to get systems: %w", err)
	}
	if _, err := system.Reset(schemas.ForceOffResetType); err != nil {
		return fmt.Errorf("failed to reset system to force power off state: %w", err)
	}
	return nil
}

// Reset performs a reset on the system using Redfish.
func (r *RedfishBaseBMC) Reset(ctx context.Context, systemURI string, resetType schemas.ResetType) error {
	system, err := r.getSystemFromUri(ctx, systemURI)
	if err != nil {
		return fmt.Errorf("failed to get systems: %w", err)
	}
	if _, err := system.Reset(resetType); err != nil {
		return fmt.Errorf("failed to reset system: %w", err)
	}
	return nil
}

// SetIndicatorLED sets the indicator LED state on the system using Redfish.
func (r *RedfishBaseBMC) SetIndicatorLED(ctx context.Context, systemURI string, state schemas.IndicatorLED) error { //nolint:staticcheck
	system, err := r.getSystemFromUri(ctx, systemURI)
	if err != nil {
		return fmt.Errorf("failed to get system: %w", err)
	}
	system.IndicatorLED = state //nolint:staticcheck
	return system.Update()
}

// GetSystems get managed systems
func (r *RedfishBaseBMC) GetSystems(ctx context.Context) ([]Server, error) {
	service := r.client.GetService()
	systems, err := service.Systems()
	if err != nil {
		return nil, fmt.Errorf("failed to get systems: %w", err)
	}
	servers := make([]Server, 0, len(systems))
	for _, s := range systems {
		if s.Boot.BootSourceOverrideTarget == "" {
			continue
		}
		servers = append(servers, Server{
			UUID:         s.UUID,
			URI:          s.ODataID,
			Model:        s.Model,
			Manufacturer: s.Manufacturer,
			PowerState:   s.PowerState,
			SerialNumber: s.SerialNumber,
		})
	}
	return servers, nil
}

// SetBootOverride sets the boot device to network boot for the next system boot
// using Redfish. Only set BootSourceOverrideMode when the BMC reports it; older
// BMCs that don't expose it will reject the field.
func (r *RedfishBaseBMC) SetBootOverride(ctx context.Context, systemURI string) error {
	system, err := r.getSystemFromUri(ctx, systemURI)
	if err != nil {
		return fmt.Errorf("failed to get systems: %w", err)
	}

	setBoot := schemas.Boot{
		BootSourceOverrideEnabled: schemas.OnceBootSourceOverrideEnabled,
		BootSourceOverrideTarget:  schemas.PxeBootSource,
	}
	// TODO: cover setting BootSourceOverrideMode with BIOS settings profile
	if system.Boot.BootSourceOverrideMode != "" && system.Boot.BootSourceOverrideMode != schemas.UEFIBootSourceOverrideMode {
		setBoot.BootSourceOverrideMode = schemas.UEFIBootSourceOverrideMode
	}

	// TODO: pass logging context from caller
	log := ctrl.LoggerFrom(ctx)
	log.V(2).Info("Setting PXE boot once", "SystemURI", systemURI, "Boot settings", setBoot)
	if err := system.SetBoot(&setBoot); err != nil {
		return fmt.Errorf("failed to set the boot order: %w", err)
	}
	return nil
}

func (r *RedfishBaseBMC) GetManager(bmcUUID string) (*schemas.Manager, error) {
	if r.client == nil {
		return nil, fmt.Errorf("no client found")
	}
	managers, err := r.client.Service.Managers()
	if err != nil {
		return nil, fmt.Errorf("failed to get managers: %w", err)
	}
	if len(managers) == 0 {
		return nil, fmt.Errorf("zero managers found")
	}

	var manager *schemas.Manager
	if len(bmcUUID) == 0 {
		manager = managers[0]
	} else {
		for _, m := range managers {
			if bmcUUID == m.UUID {
				manager = m
				break
			}
		}
		if manager == nil {
			return nil, fmt.Errorf("matching managers not found for UUID %v", bmcUUID)
		}
	}

	if manager.Manufacturer == "" {
		manager.Manufacturer = manufacturerFromOEM(manager.OEM)
	}
	return manager, nil
}

// oemKeyExclusions are OEM keys that identify firmware projects rather than vendors.
var oemKeyExclusions = map[string]bool{
	"OpenBmc": true,
}

// manufacturerFromOEM extracts a vendor name from the OEM map keys as a fallback
// when Manager.Manufacturer is not populated. It splits on [ _.-] and returns the
// first token of the first non-excluded key.
func manufacturerFromOEM(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var oem map[string]json.RawMessage
	if err := json.Unmarshal(raw, &oem); err != nil {
		return ""
	}
	keys := make([]string, 0, len(oem))
	for key := range oem {
		if oemKeyExclusions[key] || strings.ContainsRune(key, '@') {
			continue
		}
		keys = append(keys, key)
	}
	slices.Sort(keys)
	for _, key := range keys {
		fields := strings.FieldsFunc(key, func(r rune) bool {
			return r == ' ' || r == '_' || r == '.' || r == '-'
		})
		if len(fields) > 0 {
			word := fields[0]
			if len(word) <= 3 {
				return strings.ToUpper(word)
			}
			return word
		}
	}
	return ""
}

// DiscoverManager queries the BMC for available managers and returns the one
// with graphical console capabilities (non-zero MaxConcurrentSessions or
// non-empty ConnectTypesSupported). When multiple candidates match, the manager
// with the lexicographically smallest ODataID is returned for determinism.
func (r *RedfishBaseBMC) DiscoverManager(_ context.Context) (*schemas.Manager, error) {
	if r.client == nil {
		return nil, fmt.Errorf("no client found")
	}
	managers, err := r.client.Service.Managers()
	if err != nil {
		return nil, err
	}
	var candidates []*schemas.Manager
	for _, m := range managers {
		if m.GraphicalConsole.MaxConcurrentSessions != 0 ||
			len(m.GraphicalConsole.ConnectTypesSupported) != 0 {
			candidates = append(candidates, m)
		}
	}
	if len(candidates) == 0 {
		return nil, fmt.Errorf("no manager found with graphical console capabilities")
	}
	slices.SortFunc(candidates, func(a, b *schemas.Manager) int {
		return strings.Compare(a.ODataID, b.ODataID)
	})
	return candidates[0], nil
}

func (r *RedfishBaseBMC) ResetManager(ctx context.Context, bmcUUID string, resetType schemas.ResetType) error {
	manager, err := r.GetManager(bmcUUID)
	if err != nil {
		return fmt.Errorf("failed to get managers: %w", err)
	}
	if len(manager.SupportedResetTypes) > 0 && !slices.Contains(manager.SupportedResetTypes, resetType) {
		return fmt.Errorf("reset type of %v is not supported for manager %v", resetType, manager.UUID)
	}

	if _, err = manager.Reset(resetType); err != nil {
		return fmt.Errorf("failed to reset managers %v with error: %w", manager.UUID, err)
	}
	return nil
}

// GetSystemInfo retrieves information about the system using Redfish.
func (r *RedfishBaseBMC) GetSystemInfo(ctx context.Context, systemURI string) (SystemInfo, error) {
	system, err := r.getSystemFromUri(ctx, systemURI)
	if err != nil {
		return SystemInfo{}, fmt.Errorf("failed to get systems: %w", err)
	}

	memoryString := fmt.Sprintf("%.fGi", gofish.Deref(system.MemorySummary.TotalSystemMemoryGiB))
	quantity, err := resource.ParseQuantity(memoryString)
	if err != nil {
		return SystemInfo{}, fmt.Errorf("failed to parse memory quantity: %w", err)
	}

	return SystemInfo{
		SystemUUID:        system.UUID,
		SystemURI:         system.ODataID,
		Manufacturer:      system.Manufacturer,
		Model:             system.Model,
		Status:            system.Status,
		PowerState:        system.PowerState,
		SerialNumber:      system.SerialNumber,
		SKU:               system.SKU,
		IndicatorLED:      string(system.IndicatorLED), //nolint:staticcheck
		TotalSystemMemory: quantity,
	}, nil
}

func (r *RedfishBaseBMC) GetProcessors(ctx context.Context, systemURI string) ([]Processor, error) {
	system, err := r.getSystemFromUri(ctx, systemURI)
	if err != nil {
		return nil, fmt.Errorf("failed to get systems: %w", err)
	}
	systemProcessors, err := system.Processors()
	if err != nil {
		return nil, fmt.Errorf("failed to get processors: %w", err)
	}
	processors := make([]Processor, 0, len(systemProcessors))
	for _, p := range systemProcessors {
		processors = append(processors, Processor{
			ID:             p.ID,
			Type:           string(p.ProcessorType),
			Architecture:   string(p.ProcessorArchitecture),
			InstructionSet: string(p.InstructionSet),
			Manufacturer:   p.Manufacturer,
			Model:          p.Model,
			MaxSpeedMHz:    clampInt32(gofish.Deref(p.MaxSpeedMHz)),
			TotalCores:     clampInt32(gofish.Deref(p.TotalCores)),
			TotalThreads:   clampInt32(gofish.Deref(p.TotalThreads)),
		})
	}
	return processors, nil
}

func (r *RedfishBaseBMC) GetBootOrder(ctx context.Context, systemURI string) ([]string, error) {
	system, err := r.getSystemFromUri(ctx, systemURI)
	if err != nil {
		return []string{}, err
	}
	return system.Boot.BootOrder, nil
}

func (r *RedfishBaseBMC) GetBiosVersion(ctx context.Context, systemURI string) (string, error) {
	system, err := r.getSystemFromUri(ctx, systemURI)
	if err != nil {
		return "", err
	}
	return system.BiosVersion, nil
}

// SetBootOrder sets bios boot order
func (r *RedfishBaseBMC) SetBootOrder(ctx context.Context, systemURI string, bootOrder []string) error {
	system, err := r.getSystemFromUri(ctx, systemURI)
	if err != nil {
		return err
	}
	return system.SetBoot(&schemas.Boot{
		BootSourceOverrideEnabled: schemas.ContinuousBootSourceOverrideEnabled,
		BootSourceOverrideTarget:  schemas.NoneBootSource,
		BootOrder:                 bootOrder,
	},
	)
}

func (r *RedfishBaseBMC) getSystemManufacturer() (string, error) {
	systems, err := r.client.Service.Systems()
	if err != nil {
		return "", err
	}
	if len(systems) > 0 {
		return systems[0].Manufacturer, nil
	}

	return "", fmt.Errorf("no system found to determine the Manufacturer")
}

func (r *RedfishBaseBMC) GetStorages(ctx context.Context, systemURI string) ([]Storage, error) {
	system, err := r.getSystemFromUri(ctx, systemURI)
	if err != nil {
		return nil, err
	}
	var systemStorage []*schemas.Storage
	err = wait.PollUntilContextTimeout(
		ctx,
		r.options.ResourcePollingInterval,
		r.options.ResourcePollingTimeout,
		true,
		func(ctx context.Context) (bool, error) {
			systemStorage, err = system.Storage()
			if err != nil {
				log := ctrl.LoggerFrom(ctx)
				log.V(1).Info("Storage not ready yet", "error", err)
				return false, nil
			}
			return true, nil
		})
	if err != nil {
		return nil, fmt.Errorf("failed to wait for for server storages to be ready: %w", err)
	}
	result := make([]Storage, 0, len(systemStorage))
	for _, s := range systemStorage {
		storage := Storage{
			ID: s.ID, Name: s.Name,
		}
		volumes, err := s.Volumes()
		if err != nil {
			return nil, err
		}
		storage.Volumes = make([]Volume, 0, len(volumes))
		for _, v := range volumes {
			storage.Volumes = append(storage.Volumes, Volume{
				ID: v.ID, Name: v.Name,
				SizeBytes: int64(gofish.Deref(v.CapacityBytes)),
				RAIDType:  v.RAIDType,
				State:     v.Status.State,
			})
		}
		drives, err := s.Drives()
		if err != nil {
			return nil, err
		}
		storage.Drives = make([]Drive, 0, len(drives))
		for _, d := range drives {
			storage.Drives = append(storage.Drives, Drive{
				ID: d.ID, Name: d.Name,
				MediaType: string(d.MediaType),
				Type:      d.DriveFormFactor,
				SizeBytes: int64(gofish.Deref(d.CapacityBytes)),
				Vendor:    d.Manufacturer,
				Model:     d.Model,
				State:     d.Status.State,
			})
		}
		result = append(result, storage)
	}
	if len(result) == 0 {
		// if no storage is found, fall back to simpleStorage (outdated storage API)
		simpleStorages, err := system.SimpleStorage()
		result = make([]Storage, 0, len(systemStorage))
		if err != nil {
			return nil, err
		}
		for _, s := range simpleStorages {
			storage := Storage{
				ID: s.ID, Name: s.Name,
			}

			storage.Drives = make([]Drive, 0, len(s.Devices))
			for _, d := range s.Devices {
				storage.Drives = append(storage.Drives, Drive{
					Name:      d.Name,
					SizeBytes: clampUintToInt64(gofish.Deref(d.CapacityBytes)),
					Vendor:    d.Manufacturer,
					Model:     d.Model,
					State:     d.Status.State,
				})
			}
			result = append(result, storage)
		}
		return result, nil
	}
	return result, nil
}

func (r *RedfishBaseBMC) getSystemFromUri(ctx context.Context, systemURI string) (*schemas.ComputerSystem, error) {
	if len(systemURI) == 0 {
		return nil, fmt.Errorf("can not process empty URI")
	}
	var system *schemas.ComputerSystem
	if err := wait.PollUntilContextTimeout(
		ctx,
		r.options.ResourcePollingInterval,
		r.options.ResourcePollingTimeout,
		true,
		func(ctx context.Context) (bool, error) {
			var err error
			system, err = schemas.GetObject[schemas.ComputerSystem](r.client, systemURI)
			return err == nil, nil
		}); err != nil {
		return nil, fmt.Errorf("failed to wait for for server systems to be ready: %w", err)
	}
	if system.UUID != "" {
		return system, nil
	}
	return nil, fmt.Errorf("no system found for %v", systemURI)
}

func (r *RedfishBaseBMC) WaitForServerPowerState(ctx context.Context, systemURI string, powerState schemas.PowerState) error {
	if err := wait.PollUntilContextTimeout(
		ctx,
		r.options.PowerPollingInterval,
		r.options.PowerPollingTimeout,
		true,
		func(ctx context.Context) (done bool, err error) {
			sysInfo, err := r.getSystemFromUri(ctx, systemURI)
			if err != nil {
				return false, fmt.Errorf("failed to get system info: %w", err)
			}
			return sysInfo.PowerState == powerState, nil
		}); err != nil {
		return fmt.Errorf("failed to wait for for server power state: %w", err)
	}
	return nil
}
