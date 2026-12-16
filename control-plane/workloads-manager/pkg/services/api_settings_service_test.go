/*
 * SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
 * SPDX-License-Identifier: Apache-2.0
 */

package services

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"

	"github.com/dsx-ai-factory/run-ai/control-plane/workloads-manager/internal/generated/pkg/api"
	"github.com/dsx-ai-factory/run-ai/control-plane/workloads-manager/pkg/settings"
	"github.com/dsx-ai-factory/run-ai/runai-common-packages/runaidb"
	setting_pkg "github.com/dsx-ai-factory/run-ai/runai-common-packages/setting"
	"github.com/dsx-ai-factory/run-ai/runai-common-packages/setting/manager"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/onsi/gomega/types"
)

// failingSettingsDal fails every save; other methods are not expected to be called.
type failingSettingsDal struct {
	manager.SettingsDal
}

// SaveSetting's error text contains settings.ErrEnabledRequired's message, so a
// handler that matched on text instead of errors.Is would wrongly return 400.
func (failingSettingsDal) SaveSetting(string, string, bool, []byte) error {
	return errors.New("simulated storage failure: " + settings.ErrEnabledRequired.Error())
}

// useSettingsManager swaps the global settings manager for the current spec and
// restores the suite's manager afterwards.
func useSettingsManager(dal manager.SettingsDal) {
	m := manager.NewManager(dal, nil)
	Expect(m.Register(&settings.YamlSubmission{})).To(Succeed())
	setting_pkg.SetMock(m)
	DeferCleanup(func() { setting_pkg.SetMock(suiteSettingsManager) })
}

var _ = Describe("Workloads settings API", func() {
	const (
		settingsURL = "/api/v2/workloads/settings"
		tenantID    = "424201"
	)
	yamlSubmissionURL := settingsURL + "/" + string(api.WORKLOADSSETTINGSKEYENUM_YAML_SUBMISSION)

	var ctx context.Context

	BeforeEach(func() {
		ctx = setContext(tenantID, adminUser, nil)
		DeferCleanup(func() {
			_, err := runaidb.DB().Exec("DELETE FROM settings WHERE tenant_id = ?", tenantID)
			Expect(err).NotTo(HaveOccurred())
		})
	})

	serve := func(method, url, body string) *httptest.ResponseRecorder {
		router := api.NewRouter(api.NewSettingsAPIController(NewSettingsService()))
		req := httptest.NewRequest(method, url, strings.NewReader(body)).WithContext(ctx)
		response := httptest.NewRecorder()
		router.ServeHTTP(response, req)
		return response
	}

	decode := func(response *httptest.ResponseRecorder, into any) {
		Expect(json.Unmarshal(response.Body.Bytes(), into)).To(Succeed(), response.Body.String())
	}

	It("returns the default yamlSubmission setting in the settings list", func() {
		response := serve(http.MethodGet, settingsURL, "")
		Expect(response.Code).To(Equal(http.StatusOK), response.Body.String())

		var body api.WorkloadsSettingsGetResponse
		decode(response, &body)
		Expect(body.YamlSubmission.Value.Enabled).To(HaveValue(BeTrue()))
	})

	It("returns the default yamlSubmission setting by key", func() {
		response := serve(http.MethodGet, yamlSubmissionURL, "")
		Expect(response.Code).To(Equal(http.StatusOK), response.Body.String())

		var body api.GetYamlSubmission
		decode(response, &body)
		Expect(body.Value.Enabled).To(HaveValue(BeTrue()))
	})

	put := func(body string, expectedCode int) *httptest.ResponseRecorder {
		response := serve(http.MethodPut, yamlSubmissionURL, body)
		Expect(response.Code).To(Equal(expectedCode), response.Body.String())
		return response
	}

	expectStoredEnabled := func(expected bool) {
		response := serve(http.MethodGet, yamlSubmissionURL, "")
		Expect(response.Code).To(Equal(http.StatusOK), response.Body.String())
		var body api.GetYamlSubmission
		decode(response, &body)
		Expect(body.Value.Enabled).To(HaveValue(Equal(expected)))
	}

	It("persists updates so the next read sees them", func() {
		// The first PUT inserts the tenant's row; the second updates it.
		for _, enabled := range []bool{false, true} {
			response := put(`{"enabled": `+strconv.FormatBool(enabled)+`}`, http.StatusOK)
			var updated api.YamlSubmissionSetting
			decode(response, &updated)
			Expect(updated.Enabled).To(HaveValue(Equal(enabled)))

			expectStoredEnabled(enabled)
		}
	})

	DescribeTable("rejects an invalid update with a structured error and keeps the stored value",
		func(body string, message types.GomegaMatcher) {
			// Store the non-default value so a write of the default would be caught.
			put(`{"enabled": false}`, http.StatusOK)

			response := put(body, http.StatusBadRequest)
			var apiErr api.Error
			decode(response, &apiErr)
			Expect(apiErr.Code).To(BeEquivalentTo(http.StatusBadRequest))
			Expect(apiErr.Message).To(message)

			expectStoredEnabled(false)
		},
		Entry("missing enabled", `{}`, Equal("enabled is required")),
		Entry("null enabled", `{"enabled": null}`, Equal("enabled is required")),
		Entry("null body", `null`, Equal("enabled is required")),
		Entry("wrong type", `{"enabled": "yes"}`, ContainSubstring("enabled")),
		Entry("unknown field", `{"enabled": true, "unexpected": 1}`, ContainSubstring("unexpected")),
	)

	It("keeps 500 when persisting a valid update fails", func() {
		useSettingsManager(failingSettingsDal{})

		response := put(`{"enabled": false}`, http.StatusInternalServerError)
		var apiErr api.Error
		decode(response, &apiErr)
		Expect(apiErr.Code).To(BeEquivalentTo(http.StatusInternalServerError))
		Expect(apiErr.Message).NotTo(BeEmpty())
	})
})
