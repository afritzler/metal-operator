// SPDX-FileCopyrightText: 2025 Contributors to the IronCore project
// SPDX-License-Identifier: Apache-2.0

package bmc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"slices"
	"strings"

	"github.com/stmcginnis/gofish/schemas"
	ctrl "sigs.k8s.io/controller-runtime"
)

// SimpleUpdateRequestBody extends SimpleUpdateParameters with an OEM apply-time field.
type SimpleUpdateRequestBody struct {
	schemas.UpdateServiceSimpleUpdateParameters
	RedfishOperationApplyTime schemas.OperationApplyTime `json:"@Redfish.OperationApplyTime,omitempty"`
}

// upgradeRequestBodyFn builds a vendor-specific request body from update parameters.
type upgradeRequestBodyFn func(parameters *schemas.UpdateServiceSimpleUpdateParameters) *SimpleUpdateRequestBody

// upgradeTaskMonitorURIFn extracts the task monitor URI from the update response.
type upgradeTaskMonitorURIFn func(response *http.Response) (string, error)

// taskMonitorDetailsFn parses vendor-specific task monitor details.
type taskMonitorDetailsFn func(ctx context.Context, response *http.Response) (*schemas.Task, error)

type InvalidBMCSettingsError struct {
	SettingName  string
	SettingValue any
	Message      string
}

func (e *InvalidBMCSettingsError) Error() string {
	return fmt.Sprintf("invalid BMC setting %s=%v: %s", e.SettingName, e.SettingValue, e.Message)
}

// upgradeVersion is the common firmware upgrade flow shared by all vendors.
// Vendor-specific parts are injected via callbacks.
func upgradeVersion(ctx context.Context, base *RedfishBaseBMC, params *schemas.UpdateServiceSimpleUpdateParameters, requestBodyFn upgradeRequestBodyFn, taskMonitorURIFn upgradeTaskMonitorURIFn) (string, bool, error) {
	log := ctrl.LoggerFrom(ctx)
	service := base.client.GetService()

	updateService, err := service.UpdateService()
	if err != nil {
		return "", false, err
	}

	type tActions struct {
		SimpleUpdate struct {
			AllowableValues []string `json:"TransferProtocol@Redfish.AllowableValues"`
			Target          string
		} `json:"#UpdateService.SimpleUpdate"`
		StartUpdate schemas.ActionTarget `json:"#UpdateService.StartUpdate"`
	}

	var tUS struct {
		Actions tActions
	}

	if err = json.Unmarshal(updateService.RawData, &tUS); err != nil {
		return "", false, err
	}

	requestBody := requestBodyFn(params)

	updateService.DisableEtagMatch(true)

	resp, err := updateService.PostWithResponse(tUS.Actions.SimpleUpdate.Target, &requestBody)
	if err != nil {
		return "", false, err
	}
	defer func(Body io.ReadCloser) {
		if err := Body.Close(); err != nil {
			log.Error(err, "Failed to close response body")
		}
	}(resp.Body)

	// Any error past this point is fatal, as we cannot issue multiple upgrade requests.
	// Expectation is to move to failed state, and manually check the status before retrying.
	log.V(1).Info("Update has been issued", "ResponseCode", resp.StatusCode)
	if resp.StatusCode != http.StatusAccepted {
		rawBody, err := io.ReadAll(resp.Body)
		if err != nil {
			return "", true,
				fmt.Errorf("failed to accept the upgrade request and read the response body: %w, statusCode: %v",
					err, resp.StatusCode)
		}
		return "", true,
			fmt.Errorf("failed to accept the upgrade request %v, statusCode %v",
				string(rawBody), resp.StatusCode)
	}

	taskMonitorURI, err := taskMonitorURIFn(resp)
	if err != nil {
		return "", true, fmt.Errorf("failed to read task monitor URI: %w", err)
	}

	log.V(1).Info("Update has been accepted", "Response", taskMonitorURI)
	return taskMonitorURI, false, nil
}

// getUpgradeTask is the common task polling flow shared by all vendors.
func getUpgradeTask(ctx context.Context, base *RedfishBaseBMC, taskURI string, parseTaskDetails taskMonitorDetailsFn) (*schemas.Task, error) {
	log := ctrl.LoggerFrom(ctx)

	respTask, err := base.client.GetService().GetClient().Get(taskURI)
	if err != nil {
		return nil, err
	}
	defer func(Body io.ReadCloser) {
		if err := Body.Close(); err != nil {
			log.Error(err, "Failed to close response body")
		}
	}(respTask.Body)

	if respTask.StatusCode != http.StatusAccepted && respTask.StatusCode != http.StatusOK {
		respTaskRawBody, err := io.ReadAll(respTask.Body)
		if err != nil {
			return nil,
				fmt.Errorf("failed to get the upgrade Task details and read the response body: %w, statusCode: %v",
					err, respTask.StatusCode)
		}
		return nil,
			fmt.Errorf("failed to get the upgrade Task details. %v, statusCode %v",
				string(respTaskRawBody), respTask.StatusCode)
	}

	return parseTaskDetails(ctx, respTask)
}

// httpBasedGetBMCSettingAttribute retrieves BMC settings via HTTP GET.
// Shared by HPE and Lenovo which use "GET <URI>" format attributes.
func httpBasedGetBMCSettingAttribute(c schemas.Client, attributes map[string]string) (schemas.SettingsAttributes, error) {
	if c == nil {
		return nil, fmt.Errorf("failed to get client from gofish service")
	}
	result := schemas.SettingsAttributes{}
	var errs []error
	for key, data := range attributes {
		parts := strings.Fields(key)
		if len(parts) != 2 {
			errs = append(errs, fmt.Errorf("invalid attribute format: %s\n expected '<HTTP METHOD> <URI>'", key))
			continue
		}
		resp, err := c.Get(parts[1])
		if err != nil {
			errs = append(errs, fmt.Errorf("failed to GET attribute %s to URL %s: %w", key, parts[1], err))
			continue
		}
		respRawBody, err := io.ReadAll(resp.Body)
		resp.Body.Close() // nolint: errcheck
		if err != nil {
			errs = append(errs, fmt.Errorf("failed to read response body for url %s: %w", parts[1], err))
			continue
		}
		okCodes := []int{http.StatusOK, http.StatusNoContent}
		if !slices.Contains(okCodes, resp.StatusCode) {
			errs = append(errs, fmt.Errorf("failed to GET attribute %s: received status code %d", parts[1], resp.StatusCode))
			continue
		}
		var respData map[string]any
		err = json.Unmarshal(respRawBody, &respData)
		if err != nil {
			errs = append(errs, fmt.Errorf("failed to unmarshal response body for GET url %s: %w\nbody: %v", parts[1], err, string(respRawBody)))
			continue
		}
		var dataMap map[string]any
		err = json.Unmarshal([]byte(data), &dataMap)
		if err != nil {
			errs = append(errs, fmt.Errorf("failed to unmarshal spec data for url %s: %w\nbody: %v", parts[1], err, data))
			continue
		}
		if isSubMap(respData, dataMap) {
			result[key] = data
		} else {
			// All desired fields null: write-only semantics — return nil.
			allNull := len(dataMap) > 0
			for k := range dataMap {
				if v, ok := respData[k]; !ok || v != nil {
					allNull = false
					break
				}
			}
			if allNull {
				result[key] = nil
			} else {
				result[key] = string(respRawBody)
			}
		}
	}
	return result, errors.Join(errs...)
}

// httpBasedUpdateBMCAttributes applies BMC attributes via HTTP POST/PATCH, returning URI+ETag per key.
func httpBasedUpdateBMCAttributes(c schemas.Client, attrs schemas.SettingsAttributes, applyTime schemas.SettingsApplyTime) (map[string]ApplyResult, error) {
	if applyTime != schemas.ImmediateSettingsApplyTime {
		return nil, fmt.Errorf("does not support scheduled apply time for BMC attributes")
	}
	if c == nil {
		return nil, fmt.Errorf("failed to get client from gofish service")
	}
	okCodes := []int{http.StatusOK, http.StatusAccepted, http.StatusNoContent, http.StatusCreated}
	results := make(map[string]ApplyResult, len(attrs))
	var errs []error
	for attr, value := range attrs {
		parts := strings.Fields(attr)
		if len(parts) != 2 {
			errs = append(errs, fmt.Errorf("invalid attribute format: %s\n expected '<HTTP METHOD> <URI>'", attr))
			continue
		}
		url := parts[1]
		var jsonBytes []byte
		if vStr, ok := value.(string); ok {
			jsonBytes = []byte(vStr)
		} else {
			var err error
			jsonBytes, err = json.Marshal(value)
			if err != nil {
				errs = append(errs, fmt.Errorf("failed to marshal spec data for url %s: %w\nbody: %v", url, err, value))
				continue
			}
		}
		valueMap := map[string]any{}
		if err := json.Unmarshal(jsonBytes, &valueMap); err != nil {
			errs = append(errs, fmt.Errorf("failed to unmarshal spec data for url %s: %w\nbody: %v", url, err, value))
			continue
		}
		switch parts[0] {
		case http.MethodPost:
			resp, err := c.Post(url, valueMap)
			if err != nil {
				errs = append(errs, fmt.Errorf("failed to POST attribute %s to URL %s: %w", attr, url, err))
				continue
			}
			resp.Body.Close() // nolint: errcheck
			if !slices.Contains(okCodes, resp.StatusCode) {
				errs = append(errs, fmt.Errorf("failed to POST attribute %s: received status code %d", attr, resp.StatusCode))
				continue
			}
			resourceURI := resp.Header.Get("Location")
			if resourceURI == "" {
				resourceURI = url
			}
			results[attr] = ApplyResult{
				URI:    resourceURI,
				ETag:   resp.Header.Get("ETag"),
				IsPost: true,
			}

		case http.MethodPatch:
			var ifMatchHeader map[string]string
			getResp, getErr := c.Get(url)
			if getErr != nil {
				errs = append(errs, fmt.Errorf("failed to GET ETag for PATCH %s: %w", url, getErr))
				continue
			}
			_, _ = io.Copy(io.Discard, getResp.Body)
			getResp.Body.Close() // nolint: errcheck
			if getResp.StatusCode < http.StatusOK || getResp.StatusCode >= http.StatusMultipleChoices {
				errs = append(errs, fmt.Errorf("failed to GET ETag for PATCH %s: status %d", url, getResp.StatusCode))
				continue
			}
			if etag := getResp.Header.Get("ETag"); etag != "" {
				ifMatchHeader = map[string]string{"If-Match": etag}
			}
			resp, err := c.PatchWithHeaders(url, valueMap, ifMatchHeader)
			if err != nil {
				errs = append(errs, fmt.Errorf("failed to PATCH attribute %s to URL %s: %w", attr, url, err))
				continue
			}
			resp.Body.Close() // nolint: errcheck
			if !slices.Contains(okCodes, resp.StatusCode) {
				errs = append(errs, fmt.Errorf("failed to PATCH attribute %s: received status code %d", attr, resp.StatusCode))
				continue
			}
			appliedETag := resp.Header.Get("ETag")
			// HPE iLO (and possibly other BMCs) issue a "transaction" ETag in the PATCH
			// response that does not match the resource's stable GET ETag. Storing the
			// PATCH-response ETag causes FetchETags to detect a mismatch on every
			// reconcile, re-applying identical settings indefinitely. Confirmed on
			// iLO 6 v1.76 and iLO 7 (Gen12).
			if getResp, err := c.Get(url); err == nil {
				_, _ = io.Copy(io.Discard, getResp.Body)
				getResp.Body.Close() // nolint: errcheck
				if getETag := getResp.Header.Get("ETag"); getETag != "" {
					appliedETag = getETag
				}
			}
			results[attr] = ApplyResult{URI: url, ETag: appliedETag}

		default:
			errs = append(errs, fmt.Errorf("unsupported HTTP method %s for attribute %s", parts[0], attr))
		}
	}
	return results, errors.Join(errs...)
}

// isSubMap checks if sub is a subset of main (recursively for nested maps).
func isSubMap(main, sub map[string]any) bool {
	for k, vSub := range sub {
		vMain, ok := main[k]
		if !ok {
			return false
		}
		switch vSubTyped := vSub.(type) {
		case map[string]any:
			vMainTyped, ok := vMain.(map[string]any)
			if !ok || !isSubMap(vMainTyped, vSubTyped) {
				return false
			}
		default:
			if !reflect.DeepEqual(vMain, vSub) {
				return false
			}
		}
	}
	return true
}

// checkAttributes validates attributes against a filtered registry, returning
// whether a reset is required and any validation errors.
func checkAttributes(
	attrs schemas.SettingsAttributes,
	filtered map[string]schemas.Attributes,
) (reset bool, err error) {
	reset = false
	var errs []error
	// TODO: add support for Map/Object attribute types
	for name, value := range attrs {
		entryAttribute, ok := filtered[name]
		if !ok {
			err := &InvalidBMCSettingsError{
				SettingName:  name,
				SettingValue: value,
				Message:      "attribute not found or is immutable/hidden",
			}
			errs = append(errs, err)
			continue
		}
		if entryAttribute.ResetRequired {
			reset = true
		}
		// Password attrs: value is opaque and cannot be validated against registry bounds — skip.
		if entryAttribute.Type == schemas.PasswordAttributeType {
			continue
		}
		switch entryAttribute.Type {
		case schemas.IntegerAttributeType:
			if _, ok := value.(int); !ok {
				err := &InvalidBMCSettingsError{
					SettingName:  name,
					SettingValue: value,
					Message: fmt.Sprintf("attribute value has wrong type. needed '%s'",
						entryAttribute.Type,
					),
				}
				errs = append(errs, err)
			}
		case schemas.StringAttributeType:
			if _, ok := value.(string); !ok {
				err := &InvalidBMCSettingsError{
					SettingName:  name,
					SettingValue: value,
					Message: fmt.Sprintf("attribute value has wrong type. needed '%s'",
						entryAttribute.Type,
					),
				}
				errs = append(errs, err)
			}
		case schemas.EnumerationAttributeType:
			if _, ok := value.(string); !ok {
				err := &InvalidBMCSettingsError{
					SettingName:  name,
					SettingValue: value,
					Message: fmt.Sprintf("attribute value has wrong type. needed '%s'",
						entryAttribute.Type,
					),
				}
				errs = append(errs, err)
				break
			}
			var validEnum bool
			for _, attrValue := range entryAttribute.Value {
				if attrValue.ValueName == value.(string) {
					validEnum = true
					break
				}
				// Accept ValueDisplayName as input and substitute the canonical ValueName.
				if attrValue.ValueDisplayName == value.(string) {
					attrs[name] = attrValue.ValueName
					validEnum = true
					break
				}
			}
			if !validEnum {
				err := &InvalidBMCSettingsError{
					SettingName:  name,
					SettingValue: value,
					Message:      fmt.Sprintf("attributes value is unknown. Valid Attributes %v", entryAttribute.Value),
				}
				errs = append(errs, err)
			}
		case schemas.BooleanAttributeType:
			if _, ok := value.(bool); !ok {
				err := &InvalidBMCSettingsError{
					SettingName:  name,
					SettingValue: value,
					Message: fmt.Sprintf("attribute value has wrong type. needed '%s'",
						entryAttribute.Type,
					),
				}
				errs = append(errs, err)
			}
		default:
			err := &InvalidBMCSettingsError{
				SettingName:  name,
				SettingValue: value,
				Message: fmt.Sprintf("attribute value has wrong type. needed '%s'",
					entryAttribute.Type,
				),
			}
			errs = append(errs, err)
		}
	}
	return reset, errors.Join(errs...)
}

// pendingCheckFn checks if a single firmware inventory item is pending/staged.
type pendingCheckFn func(*schemas.SoftwareInventory) bool

// getComponentFiltersFn returns vendor-specific component filters for a component type.
type getComponentFiltersFn func(ComponentType) []string

// matchComponentFilterFn checks if a component matches any filter.
type matchComponentFilterFn func(*schemas.SoftwareInventory, []string) bool

// checkPendingComponentUpgrade is the shared logic for checking pending component upgrades.
// Vendor-specific behavior is injected via callbacks.
func checkPendingComponentUpgrade(ctx context.Context, base *RedfishBaseBMC, componentType ComponentType, getFilters getComponentFiltersFn, matchFilter matchComponentFilterFn, checkPending pendingCheckFn,
) (bool, error) {
	log := ctrl.LoggerFrom(ctx)

	service := base.client.GetService()
	updateService, err := service.UpdateService()
	if err != nil {
		return false, fmt.Errorf("failed to get UpdateService: %w", err)
	}

	firmwareInventory, err := updateService.FirmwareInventory()
	if err != nil {
		return false, fmt.Errorf("failed to get FirmwareInventory: %w", err)
	}

	filters := getFilters(componentType)
	for _, fw := range firmwareInventory {
		if !matchFilter(fw, filters) {
			continue
		}
		if checkPending(fw) {
			log.V(1).Info("Found pending component upgrade",
				"id", fw.ID,
				"version", fw.Version)
			return true, nil
		}
	}

	return false, nil
}

// httpFetchETags issues a GET for each URI and returns URI → ETag. Shared by HPE and Lenovo.
func httpFetchETags(c schemas.Client, uris []string) (map[string]string, error) {
	if c == nil {
		return nil, fmt.Errorf("failed to get client for FetchETags")
	}
	result := make(map[string]string, len(uris))
	var errs []error
	for _, uri := range uris {
		resp, err := c.Get(uri)
		if err != nil {
			// 404: POST-created resource gone — treat as empty, not an error.
			var redfishErr *schemas.Error
			if errors.As(err, &redfishErr) && redfishErr.HTTPReturnedStatusCode == http.StatusNotFound {
				result[uri] = ""
				continue
			}
			errs = append(errs, fmt.Errorf("FetchETags GET %s: %w", uri, err))
			continue
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close() // nolint: errcheck
		if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
			errs = append(errs, fmt.Errorf("FetchETags GET %s: unexpected status %d", uri, resp.StatusCode))
			continue
		}
		result[uri] = resp.Header.Get("ETag")
	}
	return result, errors.Join(errs...)
}
