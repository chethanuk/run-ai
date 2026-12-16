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
	settingDal "github.com/dsx-ai-factory/run-ai/runai-common-packages/setting/database"
	"github.com/dsx-ai-factory/run-ai/runai-common-packages/setting/manager"
	"github.com/google/uuid"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/onsi/gomega/types"
)

type saveAttempt struct {
	key, tenantID string
	updateByUser  bool
	value         string
}

// failingSettingsDal records and fails every save; other methods are not expected to be called.
type failingSettingsDal struct {
	manager.SettingsDal
	saves []saveAttempt
}

// SaveSetting's error text contains "validation error" and settings.ErrEnabledRequired's
// message, so a handler that classified it by substring would wrongly return 400.
func (d *failingSettingsDal) SaveSetting(key, tenantID string, updateByUser bool, value []byte) error {
	d.saves = append(d.saves, saveAttempt{key: key, tenantID: tenantID, updateByUser: updateByUser, value: string(value)})
	return errors.New("validation error: simulated storage failure: " + settings.ErrEnabledRequired.Error())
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
	yamlSubmissionKey := string(api.WORKLOADSSETTINGSKEYENUM_YAML_SUBMISSION)
	yamlSubmissionURL := settingsURL + "/" + yamlSubmissionKey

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

	// storedRows reads the tenant's yamlSubmission rows straight from the settings table.
	storedRows := func() []settingDal.Setting {
		all, err := settingDal.NewSettingDAL().GetSettingsByTenantId(tenantID)
		Expect(err).NotTo(HaveOccurred())
		var rows []settingDal.Setting
		for _, row := range *all {
			if row.Key == yamlSubmissionKey {
				rows = append(rows, row)
			}
		}
		return rows
	}

	It("persists updates so the next read sees them", func() {
		// The first PUT inserts the tenant's row; the second updates it in place.
		// true is also the default, so the row itself is checked, not only GET.
		var rowID uuid.UUID
		for i, enabled := range []bool{false, true} {
			value := `{"enabled":` + strconv.FormatBool(enabled) + `}`
			response := put(value, http.StatusOK)
			var updated api.YamlSubmissionSetting
			decode(response, &updated)
			Expect(updated.Enabled).To(HaveValue(Equal(enabled)))

			expectStoredEnabled(enabled)

			rows := storedRows()
			Expect(rows).To(HaveLen(1))
			Expect(string(rows[0].Value)).To(MatchJSON(value))
			if i == 0 {
				rowID = rows[0].ID
			}
			Expect(rows[0].ID).To(Equal(rowID))
		}
	})

	DescribeTable("rejects an invalid update with a structured error and keeps the stored value",
		func(seedRow bool, body string, message types.GomegaMatcher) {
			if seedRow {
				// Store the non-default value so a write of the default would be caught.
				put(`{"enabled": false}`, http.StatusOK)
			}
			before := storedRows()
			if seedRow {
				Expect(before).To(HaveLen(1))
			} else {
				Expect(before).To(BeEmpty())
			}

			response := put(body, http.StatusBadRequest)
			var apiErr api.Error
			decode(response, &apiErr)
			Expect(apiErr.Code).To(BeEquivalentTo(http.StatusBadRequest))
			Expect(apiErr.Message).To(message)

			// Same id, value, updated_at and updated_by_customer: the row was not written.
			Expect(storedRows()).To(Equal(before))
		},
		Entry("missing enabled", true, `{}`, Equal("enabled is required")),
		Entry("null enabled", true, `{"enabled": null}`, Equal("enabled is required")),
		Entry("null body", true, `null`, Equal("enabled is required")),
		Entry("missing enabled with no stored row", false, `{}`, Equal("enabled is required")),
		Entry("wrong type", true, `{"enabled": "yes"}`, ContainSubstring("incompatible with enabled of type bool")),
		Entry("unknown field", true, `{"enabled": true, "unexpected": 1}`, ContainSubstring(`unknown field "unexpected"`)),
	)

	It("keeps 500 when persisting a valid update fails", func() {
		dal := &failingSettingsDal{}
		useSettingsManager(dal)

		response := put(`{"enabled": false}`, http.StatusInternalServerError)
		var apiErr api.Error
		decode(response, &apiErr)
		Expect(apiErr.Code).To(BeEquivalentTo(http.StatusInternalServerError))
		Expect(apiErr.Message).NotTo(BeEmpty())

		Expect(dal.saves).To(HaveLen(1))
		Expect(dal.saves[0].key).To(Equal(yamlSubmissionKey))
		Expect(dal.saves[0].tenantID).To(Equal(tenantID))
		Expect(dal.saves[0].updateByUser).To(BeTrue())
		Expect(dal.saves[0].value).To(MatchJSON(`{"enabled":false}`))
	})
})
