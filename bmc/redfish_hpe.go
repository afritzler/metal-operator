// SPDX-FileCopyrightText: 2025 Contributors to the IronCore project
// SPDX-License-Identifier: Apache-2.0

package bmc

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/stmcginnis/gofish/schemas"
)

// HPERedfishBMC is the HPE-specific implementation of the BMC interface.
type HPERedfishBMC struct {
	*RedfishBaseBMC
}

// --- BMC interface method overrides ---

func (r *HPERedfishBMC) GetBMCAttributeValues(ctx context.Context, req GetBMCAttributeValuesRequest) (schemas.SettingsAttributes, error) {
	attributes := req.Attributes
	if len(attributes) == 0 {
		return nil, nil
	}
	return httpBasedGetBMCSettingAttribute(r.client.GetService().GetClient(), attributes)
}

func (r *HPERedfishBMC) GetBMCPendingAttributeValues(_ context.Context, _ string) (schemas.SettingsAttributes, error) {
	return schemas.SettingsAttributes{}, nil
}

func (r *HPERedfishBMC) SetBMCAttributesImmediately(_ context.Context, _ string, attributes schemas.SettingsAttributes) (map[string]ApplyResult, error) {
	if len(attributes) == 0 {
		return nil, nil
	}
	return httpBasedUpdateBMCAttributes(r.client.GetService().GetClient(), attributes, schemas.ImmediateSettingsApplyTime)
}

func (r *HPERedfishBMC) CheckBMCAttributes(_ context.Context, _ string, _ schemas.SettingsAttributes) (bool, error) {
	return false, nil
}

// FetchETags returns the current ETag for each URI. HPE iLO exposes ETags on BIOS settings resources.
func (r *HPERedfishBMC) FetchETags(_ context.Context, uris []string) (map[string]string, error) {
	return httpFetchETags(r.client.GetService().GetClient(), uris)
}

// CreateEventSubscription overrides the base implementation to omit DeliveryRetryPolicy.
// HPE iLO firmware does not support the DeliveryRetryPolicy property in EventDestination
// POST requests and returns: "PropertyNotWritableOrUnknown: DeliveryRetryPolicy is not writable or unknown"
// Even when the EventService advertises retry capabilities, iLO rejects this field.
func (r *HPERedfishBMC) CreateEventSubscription(
	ctx context.Context,
	destination string,
	eventFormatType schemas.EventFormatType,
	retry schemas.DeliveryRetryPolicy,
) (string, error) {
	service := r.client.GetService()
	ev, err := service.EventService()
	if err != nil {
		return "", fmt.Errorf("failed to get event service: %w", err)
	}
	if !ev.ServiceEnabled {
		return "", fmt.Errorf("event service is not enabled")
	}

	payload := &subscriptionPayload{
		Destination:     destination,
		EventFormatType: eventFormatType,
		Protocol:        schemas.RedfishEventDestinationProtocol,
		Context:         "metal-operator",
		// DeliveryRetryPolicy intentionally omitted: HPE iLO rejects it.
		// EventTypes intentionally omitted: HPE iLO infers the type from EventFormatType.
	}
	return r.postEventSubscription(ev.SubscriptionsLink, ev.GetClient(), payload, destination, hpeIsDuplicate)
}

// --- Firmware upgrade overrides ---

func (r *HPERedfishBMC) hpeBuildRequestBody(parameters *schemas.UpdateServiceSimpleUpdateParameters) *SimpleUpdateRequestBody {
	body := &SimpleUpdateRequestBody{}
	body.ForceUpdate = parameters.ForceUpdate
	body.ImageURI = parameters.ImageURI
	body.Password = parameters.Password
	body.Username = parameters.Username
	body.Targets = parameters.Targets
	body.TransferProtocol = parameters.TransferProtocol
	return body
}

func (r *HPERedfishBMC) hpeExtractTaskMonitorURI(response *http.Response) (string, error) {
	rawBody, err := io.ReadAll(response.Body)
	if err != nil {
		return "", fmt.Errorf("failed to read the response body %w %v", err, rawBody)
	}

	var tResp struct {
		TaskMonitor string
	}
	if err = json.Unmarshal(rawBody, &tResp); err != nil {
		return "", fmt.Errorf("failed to Unmarshal taskMonitor URI %w", err)
	}

	if tResp.TaskMonitor != "" {
		return tResp.TaskMonitor, nil
	}

	if loc := response.Header.Get("Location"); loc != "" {
		return loc, nil
	}

	return "", fmt.Errorf("task monitor URI not found in response body or Location header")
}

func (r *HPERedfishBMC) hpeParseTaskDetails(_ context.Context, taskMonitorResponse *http.Response) (*schemas.Task, error) {
	task := &schemas.Task{}
	rawBody, err := io.ReadAll(taskMonitorResponse.Body)
	if err != nil {
		return nil, err
	}

	if err = json.Unmarshal(rawBody, &task); err != nil {
		return nil, err
	}

	if task.TaskState == "" && task.ODataID == "" {
		type errTask struct {
			Code         string              `json:"code"`
			Message      string              `json:"message"`
			ExtendedInfo []map[string]string `json:"@Message.ExtendedInfo"`
		}
		var tTask struct {
			Error errTask `json:"error"`
		}
		if err = json.Unmarshal(rawBody, &tTask); err != nil {
			return task,
				fmt.Errorf("unable to extract the completed task details %v. \nResponse body %v",
					err, string(rawBody))
		}
		if len(tTask.Error.ExtendedInfo) > 0 {
			if msgID, ok := tTask.Error.ExtendedInfo[0]["MessageId"]; ok && strings.Contains(msgID, "Success") {
				task.TaskState = schemas.CompletedTaskState
				task.PercentComplete = new(uint(100))
				task.TaskStatus = schemas.OKHealth
				return task, nil
			}
		}
		return task, fmt.Errorf("unable to find the state of the Task %v", string(rawBody))
	}

	return task, nil
}

func (r *HPERedfishBMC) UpgradeBiosVersion(ctx context.Context, _ string, parameters *schemas.UpdateServiceSimpleUpdateParameters) (string, bool, error) {
	return upgradeVersion(ctx, r.RedfishBaseBMC, parameters, r.hpeBuildRequestBody, r.hpeExtractTaskMonitorURI)
}

func (r *HPERedfishBMC) GetBiosUpgradeTask(ctx context.Context, _ string, taskURI string) (*schemas.Task, error) {
	return getUpgradeTask(ctx, r.RedfishBaseBMC, taskURI, r.hpeParseTaskDetails)
}

func (r *HPERedfishBMC) UpgradeBMCVersion(ctx context.Context, _ string, parameters *schemas.UpdateServiceSimpleUpdateParameters) (string, bool, error) {
	return upgradeVersion(ctx, r.RedfishBaseBMC, parameters, r.hpeBuildRequestBody, r.hpeExtractTaskMonitorURI)
}

func (r *HPERedfishBMC) GetBMCUpgradeTask(ctx context.Context, _ string, taskURI string) (*schemas.Task, error) {
	return getUpgradeTask(ctx, r.RedfishBaseBMC, taskURI, r.hpeParseTaskDetails)
}

// CheckBMCPendingComponentUpgrade checks for staged component upgrades (HPE: Staged=true).
// NOTE: HPE firmware entries use numeric IDs, so matching is done via fw.Name.
func (r *HPERedfishBMC) CheckBMCPendingComponentUpgrade(ctx context.Context, componentType ComponentType) (bool, error) {
	if componentType != ComponentTypeBMC && componentType != ComponentTypeBIOS {
		return false, fmt.Errorf("unsupported component type: %q", componentType)
	}
	return checkPendingComponentUpgrade(ctx, r.RedfishBaseBMC, componentType, r.hpeGetComponentFilters, r.hpeMatchesComponentFilter, r.hpeCheckPending)
}

func (r *HPERedfishBMC) hpeGetComponentFilters(componentType ComponentType) []string {
	switch componentType {
	case ComponentTypeBMC:
		return []string{"iLO"}
	case ComponentTypeBIOS:
		return []string{"System ROM"}
	default:
		return []string{}
	}
}

func (r *HPERedfishBMC) hpeMatchesComponentFilter(fw *schemas.SoftwareInventory, filters []string) bool {
	nameUpper := strings.ToUpper(fw.Name)
	for _, filter := range filters {
		if strings.Contains(nameUpper, strings.ToUpper(filter)) {
			return true
		}
	}
	return false
}

func (r *HPERedfishBMC) hpeCheckPending(fw *schemas.SoftwareInventory) bool {
	return fw.Staged
}
