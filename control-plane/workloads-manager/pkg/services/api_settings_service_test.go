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

func (failingSettingsDal) SaveSetting(string, string, bool, []byte) error {
	return errors.New("validation error: simulated storage failure")
}

// useSettingsManager swaps the global settings manager for the current spec and
// restores one equivalent to TestCrud's setting_pkg.Init(nil, nil) afterwards.
func useSettingsManager(dal manager.SettingsDal) {
	swap := func(dal manager.SettingsDal) {
		m := manager.NewManager(dal, nil)
		Expect(m.Register(&settings.YamlSubmission{})).To(Succeed())
		setting_pkg.SetMock(m)
	}
	swap(dal)
	DeferCleanup(func() { swap(nil) })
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

	It("persists an update so the next read sees it", func() {
		response := serve(http.MethodPut, yamlSubmissionURL, `{"enabled": false}`)
		Expect(response.Code).To(Equal(http.StatusOK), response.Body.String())
		var updated api.YamlSubmissionSetting
		decode(response, &updated)
		Expect(updated.Enabled).To(HaveValue(BeFalse()))

		response = serve(http.MethodGet, yamlSubmissionURL, "")
		Expect(response.Code).To(Equal(http.StatusOK), response.Body.String())
		var body api.GetYamlSubmission
		decode(response, &body)
		Expect(body.Value.Enabled).To(HaveValue(BeFalse()))
	})

	DescribeTable("rejects an invalid update with a structured error",
		func(body string, expectedCode int, message types.GomegaMatcher) {
			response := serve(http.MethodPut, yamlSubmissionURL, body)
			Expect(response.Code).To(Equal(expectedCode), response.Body.String())

			var apiErr api.Error
			decode(response, &apiErr)
			Expect(apiErr.Code).To(BeEquivalentTo(expectedCode))
			Expect(apiErr.Message).To(message)
		},
		Entry("missing enabled", `{}`, http.StatusBadRequest, Equal("enabled is required")),
		Entry("null enabled", `{"enabled": null}`, http.StatusBadRequest, Equal("enabled is required")),
		Entry("wrong type", `{"enabled": "yes"}`, http.StatusBadRequest, ContainSubstring("enabled")),
		Entry("unknown field", `{"enabled": true, "unexpected": 1}`, http.StatusBadRequest, ContainSubstring("unexpected")),
	)

	It("keeps 500 when persisting a valid update fails", func() {
		useSettingsManager(failingSettingsDal{})

		response := serve(http.MethodPut, yamlSubmissionURL, `{"enabled": false}`)
		Expect(response.Code).To(Equal(http.StatusInternalServerError), response.Body.String())

		var apiErr api.Error
		decode(response, &apiErr)
		Expect(apiErr.Code).To(BeEquivalentTo(http.StatusInternalServerError))
		Expect(apiErr.Message).To(ContainSubstring("simulated storage failure"))
	})
})
