// SPDX-FileCopyrightText: 2024 Contributors to the IronCore project
// SPDX-License-Identifier: Apache-2.0

package bmc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/stmcginnis/gofish/schemas"
)

var _ BMC = (*RedfishLocalBMC)(nil)

const (
	DummyMockTaskForUpgrade = "/redfish/v1/TaskService/Tasks/upgrade"
)

// RedfishLocalBMC implements the BMC interface for Redfish.
type RedfishLocalBMC struct {
	*RedfishBaseBMC
}

// NewRedfishLocalBMCClient creates a new RedfishLocalBMC with the given connection details.
// Authentication is validated by the mock HTTP server via the standard Basic Auth header.
func NewRedfishLocalBMCClient(ctx context.Context, options Options) (BMC, error) {
	bmc, err := newRedfishBaseBMCClient(ctx, options)
	if err != nil {
		return nil, err
	}
	return &RedfishLocalBMC{RedfishBaseBMC: bmc}, nil
}

// UpgradeBiosVersion initiates a BIOS upgrade.
func (r *RedfishLocalBMC) UpgradeBiosVersion(ctx context.Context, _ string, params *schemas.UpdateServiceSimpleUpdateParameters) (string, bool, error) {
	return upgradeVersion(ctx, r.RedfishBaseBMC, params, localBuildBiosRequestBody, localExtractTaskMonitorURI)
}

// GetBiosUpgradeTask retrieves the status of a BIOS upgrade task.
func (r *RedfishLocalBMC) GetBiosUpgradeTask(ctx context.Context, _ string, taskURI string) (*schemas.Task, error) {
	return getUpgradeTask(ctx, r.RedfishBaseBMC, taskURI, localParseTaskDetails)
}

// SetBMCAttributesImmediately sets BMC attributes via HTTP PATCH and returns URI+ETag per key.
func (r *RedfishLocalBMC) SetBMCAttributesImmediately(ctx context.Context, bmcUUID string, attributes schemas.SettingsAttributes) (map[string]ApplyResult, error) {
	if len(attributes) == 0 {
		return nil, nil
	}
	manager, err := r.GetManager(bmcUUID)
	if err != nil {
		return nil, fmt.Errorf("failed to get manager: %w", err)
	}
	var managerData struct {
		Settings schemas.Settings `json:"@Redfish.Settings"`
	}
	if err := json.Unmarshal(manager.RawData, &managerData); err != nil {
		return nil, fmt.Errorf("failed to parse manager data: %w", err)
	}
	data := map[string]any{
		"Attributes":                 attributes,
		"@Redfish.SettingsApplyTime": map[string]string{"ApplyTime": string(schemas.ImmediateSettingsApplyTime)},
	}
	resp, err := manager.GetClient().Patch(managerData.Settings.SettingsObject, data)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close() // nolint: errcheck
	if resp.StatusCode != http.StatusNoContent && resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusAccepted {
		return nil, fmt.Errorf("PATCH %s returned status %d", managerData.Settings.SettingsObject, resp.StatusCode)
	}

	etag := resp.Header.Get("ETag")
	results := make(map[string]ApplyResult, len(attributes))
	for key := range attributes {
		results[key] = ApplyResult{URI: managerData.Settings.SettingsObject, ETag: etag}
	}
	return results, nil
}

// GetBMCAttributeValues retrieves specific BMC attribute values via HTTP from the BMC manager.
// Integer-typed attributes are converted from float64 (JSON default) to int to match controller expectations.
func (r *RedfishLocalBMC) GetBMCAttributeValues(ctx context.Context, req GetBMCAttributeValuesRequest) (schemas.SettingsAttributes, error) {
	UUID, attributes := req.UUID, req.Attributes
	if len(attributes) == 0 {
		return nil, nil
	}

	filtered, err := r.getFilteredBMCRegistryAttributes(ctx, false, false)
	if err != nil {
		return nil, fmt.Errorf("failed to get filtered BMC attributes: %w", err)
	}

	manager, err := r.GetManager(UUID)
	if err != nil {
		return nil, fmt.Errorf("failed to get BMC manager: %w", err)
	}

	var raw struct {
		Attributes schemas.SettingsAttributes `json:"Attributes"`
	}
	if err := json.Unmarshal(manager.RawData, &raw); err != nil {
		return nil, fmt.Errorf("failed to parse manager attributes: %w", err)
	}

	result := make(schemas.SettingsAttributes, len(attributes))
	for key := range attributes {
		entry, ok := filtered[key]
		if !ok {
			continue
		}
		val := raw.Attributes[key]
		// JSON numbers are float64; convert to int for integer-typed attributes so
		// the controller's type switch produces int-typed diff values for checkAttributes.
		if strings.EqualFold(string(entry.Type), "integer") {
			if f, ok := val.(float64); ok {
				val = int(f)
			}
		}
		result[key] = val
	}
	return result, nil
}

// GetBMCPendingAttributeValues returns pending BMC attribute values by navigating the manager's
// @Redfish.Settings.SettingsObject link, mirroring the Dell pattern.
func (r *RedfishLocalBMC) GetBMCPendingAttributeValues(ctx context.Context, uuid string) (schemas.SettingsAttributes, error) {
	manager, err := r.GetManager(uuid)
	if err != nil {
		return nil, fmt.Errorf("failed to get manager: %w", err)
	}
	var managerData struct {
		Settings schemas.Settings `json:"@Redfish.Settings"`
	}
	if err := json.Unmarshal(manager.RawData, &managerData); err != nil {
		return nil, fmt.Errorf("failed to parse manager data: %w", err)
	}
	var pending struct {
		Attributes schemas.SettingsAttributes `json:"Attributes"`
	}
	if err := r.GetEntityFromUri(ctx, managerData.Settings.SettingsObject, manager.GetClient(), &pending); err != nil {
		return nil, fmt.Errorf("failed to get pending BMC attributes: %w", err)
	}
	return pending.Attributes, nil
}

// getFilteredBMCRegistryAttributes fetches the BMC attribute registry from the server and
// filters by readOnly / immutable flags, returning a map keyed by attribute name.
func (r *RedfishLocalBMC) getFilteredBMCRegistryAttributes(ctx context.Context, readOnly, immutable bool) (map[string]schemas.Attributes, error) {
	var bmcRegistry schemas.AttributeRegistry
	if err := r.GetEntityFromUri(ctx, "/redfish/v1/Registries/BMCAttributeRegistry", r.client.GetService().GetClient(), &bmcRegistry); err != nil {
		return nil, fmt.Errorf("failed to fetch BMC attribute registry: %w", err)
	}

	filtered := make(map[string]schemas.Attributes)
	for _, entry := range bmcRegistry.RegistryEntries.Attributes {
		if entry.Immutable == immutable && entry.ReadOnly == readOnly && !entry.Hidden {
			filtered[entry.AttributeName] = entry
		}
	}
	return filtered, nil
}

// CheckBMCAttributes validates BMC attributes against the server-side registry.
func (r *RedfishLocalBMC) CheckBMCAttributes(ctx context.Context, UUID string, attrs schemas.SettingsAttributes) (bool, error) {
	filtered, err := r.getFilteredBMCRegistryAttributes(ctx, false, false)
	if err != nil || len(filtered) == 0 {
		return false, err
	}
	return checkAttributes(attrs, filtered)
}

// FetchETags returns the ETag for each URI. A 404 stores an empty string to support ephemeral POST resources.
func (r *RedfishLocalBMC) FetchETags(ctx context.Context, uris []string) (map[string]string, error) {
	if len(uris) == 0 {
		return nil, nil
	}
	manager, err := r.GetManager("")
	if err != nil {
		return nil, fmt.Errorf("failed to get manager for ETag fetch: %w", err)
	}
	c := manager.GetClient()
	result := make(map[string]string, len(uris))
	for _, uri := range uris {
		resp, err := c.Get(uri)
		if err != nil {
			// 404: POST-created resource gone — treat as empty, not an error.
			var redfishErr *schemas.Error
			if errors.As(err, &redfishErr) && redfishErr.HTTPReturnedStatusCode == http.StatusNotFound {
				result[uri] = ""
				continue
			}
			return result, fmt.Errorf("failed to GET %s for ETag: %w", uri, err)
		}
		result[uri] = resp.Header.Get("ETag")
		_ = resp.Body.Close()
	}
	return result, nil
}

// UpgradeBMCVersion initiates a BMC upgrade.
func (r *RedfishLocalBMC) UpgradeBMCVersion(ctx context.Context, _ string, params *schemas.UpdateServiceSimpleUpdateParameters) (string, bool, error) {
	return upgradeVersion(ctx, r.RedfishBaseBMC, params, localBuildBMCRequestBody, localExtractTaskMonitorURI)
}

// GetBMCUpgradeTask retrieves the status of a BMC upgrade task.
func (r *RedfishLocalBMC) GetBMCUpgradeTask(ctx context.Context, _ string, taskURI string) (*schemas.Task, error) {
	return getUpgradeTask(ctx, r.RedfishBaseBMC, taskURI, localParseTaskDetails)
}

// localBuildBiosRequestBody builds a SimpleUpdate request body for a BIOS
// upgrade, injecting the standard BIOS FirmwareInventory URI as the target so
// the mock server can resolve which System resource to update dynamically.
func localBuildBiosRequestBody(params *schemas.UpdateServiceSimpleUpdateParameters) *SimpleUpdateRequestBody {
	body := &SimpleUpdateRequestBody{UpdateServiceSimpleUpdateParameters: *params}
	if len(body.Targets) == 0 {
		body.Targets = []string{"/redfish/v1/UpdateService/FirmwareInventory/BIOS"}
	}
	return body
}

// localBuildBMCRequestBody builds a SimpleUpdate request body for a BMC
// upgrade, injecting the standard BMC FirmwareInventory URI as the target so
// the mock server can resolve which Manager resource to update dynamically.
func localBuildBMCRequestBody(params *schemas.UpdateServiceSimpleUpdateParameters) *SimpleUpdateRequestBody {
	body := &SimpleUpdateRequestBody{UpdateServiceSimpleUpdateParameters: *params}
	if len(body.Targets) == 0 {
		body.Targets = []string{"/redfish/v1/UpdateService/FirmwareInventory/BMC"}
	}
	return body
}

// localExtractTaskMonitorURI extracts the task URI from the Location response header.
func localExtractTaskMonitorURI(response *http.Response) (string, error) {
	if loc := response.Header.Get("Location"); loc != "" {
		return loc, nil
	}
	var body struct {
		OdataID string `json:"@odata.id,omitempty"`
	}
	data, err := io.ReadAll(response.Body)
	if err != nil {
		return "", fmt.Errorf("failed to read response body: %w", err)
	}
	if len(data) > 0 {
		if err := json.Unmarshal(data, &body); err == nil && body.OdataID != "" {
			return body.OdataID, nil
		}
	}
	return "", fmt.Errorf("unable to extract task URI from SimpleUpdate response")
}

// localParseTaskDetails reads and parses the task from the response body.
func localParseTaskDetails(_ context.Context, response *http.Response) (*schemas.Task, error) {
	data, err := io.ReadAll(response.Body)
	if err != nil {
		return nil, fmt.Errorf("failed to read task response body: %w", err)
	}
	task := &schemas.Task{}
	if err := json.Unmarshal(data, task); err != nil {
		return nil, fmt.Errorf("failed to parse task: %w", err)
	}
	return task, nil
}

// CheckBMCPendingComponentUpgrade returns false for local provider.
// This is the expected behavior for non-real hardware environments; vendor implementations
// (Dell, HPE, Lenovo) override this to check actual firmware inventory.
func (r *RedfishLocalBMC) CheckBMCPendingComponentUpgrade(_ context.Context, _ ComponentType) (bool, error) {
	return false, nil
}

// SetBootOverride sets the boot device for the next system boot using Redfish.
func (r *RedfishLocalBMC) SetBootOverride(ctx context.Context, systemURI string) error {
	return r.RedfishBaseBMC.SetBootOverride(ctx, systemURI)
}
