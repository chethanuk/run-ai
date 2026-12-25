/*
 * SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
 * SPDX-License-Identifier: Apache-2.0
 */

package testing

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"

	authorization_client "github.com/dsx-ai-factory/run-ai/control-plane/authorization/pkg/client"
	authorization_api "github.com/dsx-ai-factory/run-ai/control-plane/authorization/pkg/client/generated"
	authorization_utils "github.com/dsx-ai-factory/run-ai/control-plane/authorization/pkg/client/helpers"
	auth_mocks "github.com/dsx-ai-factory/run-ai/control-plane/authorization/pkg/client/mocks"
	clustersOpenapi "github.com/dsx-ai-factory/run-ai/control-plane/cluster-service/pkg/client/generated"
	"github.com/dsx-ai-factory/run-ai/control-plane/cluster-service/pkg/client/mocks"
	"github.com/dsx-ai-factory/run-ai/control-plane/org-unit-service/generated/pkg/api"
	"github.com/dsx-ai-factory/run-ai/control-plane/org-unit-service/pkg/services"
	"github.com/dsx-ai-factory/run-ai/control-plane/org-unit-service/pkg/services/departments"
	"github.com/dsx-ai-factory/run-ai/control-plane/org-unit-service/pkg/services/projects"
	"github.com/dsx-ai-factory/run-ai/runai-common-packages/runaidb"
	"github.com/google/uuid"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/stretchr/testify/mock"
	"k8s.io/utils/ptr"
)

// Fixtures (tenant A unless noted). Departments carry their own quota; allocation comes from child projects.
//
//	d1 cluster1: default gpu 8 cpu 10 mem 1 GB,   np2 gpu 4 cpu 5   mem 500 Mib  -> gpu 12, cpu 15, mem 1524.288 MB
//	d2 cluster1: default gpu 2 cpu -  mem 100 MB, np2 gpu 1 cpu -   mem 100 MB   -> gpu 3,  cpu NULL (unset), mem 200 MB
//	d3 cluster2: default gpu -1 cpu -1 mem 1 GB,  np2 gpu 2 cpu 1   mem 1 GB     -> gpu unlimited, cpu unlimited, mem 2000 MB
//	d4 cluster1: no resources, no projects. Without resources rows it has no quota and adds nothing to totals.
//	tenant B dB on cluster1 (same cluster id): gpu 100+100, child pB
//
// Quota totals follow department_status_view: any NULL row -> NULL (""), else any -1 row -> -1, else the sum.
//
// Child allocation through getProjectStatusRequest(x): per project gpu 2x+3, cpu 1000*(2x+3), memory 100*(2x+3),
// non-preemptible gpu 2x+5 (default pool x / x+1, np2 x+3 / x+4).
//
//	p1a (d1) x=1 -> gpu 5; p1b (d1) x=2 -> gpu 7; p2a (d2) x=0 -> gpu 3 (default pool 0); p3a (d3) x=4 -> gpu 11; pB x=50 -> gpu 103
var _ = Describe("Department telemetry", Ordered, ContinueOnFailure, func() {
	const tenantA, tenantB = "75541", "75542"
	ctxA := SetContext(tenantA, TestUser)
	ctxB := SetContext(tenantB, TestUser)
	// Telemetry reads carry the authorization result the middleware installs; fixture writes do not need one.
	tenantScope := func(ctx context.Context, tenantId string) context.Context {
		return context.WithValue(ctx, authorization_utils.PermittedScopesKey, &authorization_api.PermittedScopes{Tenants: []string{tenantId}})
	}
	readA := tenantScope(ctxA, tenantA)

	// ids maps fixture keys used in table entries ("d1", "cluster1", ...) to real ids created in BeforeAll.
	ids := map[string]string{"cluster1": uuid.New().String(), "cluster2": uuid.New().String(), "cluster3": uuid.New().String()}
	resolve := func(key string) string {
		if id, ok := ids[key]; ok {
			return id
		}
		return key
	}

	var departmentApiService api.DepartmentsAPIServicer
	var projectApiService api.ProjectsAPIServicer

	type query struct {
		clusterId    string
		nodepoolName string
		departmentId string
		groupBy      []string
	}

	scopedCtx := func(ctx context.Context, scopes *authorization_api.PermittedScopes) context.Context {
		if scopes == nil {
			return ctx
		}
		resolved := &authorization_api.PermittedScopes{System: scopes.System, Tenants: scopes.Tenants}
		for _, key := range scopes.Clusters {
			resolved.Clusters = append(resolved.Clusters, resolve(key))
		}
		for _, key := range scopes.Departments {
			resolved.Departments = append(resolved.Departments, resolve(key))
		}
		for _, key := range scopes.Projects {
			resolved.Projects = append(resolved.Projects, resolve(key))
		}
		return context.WithValue(ctx, authorization_utils.PermittedScopesKey, resolved)
	}

	// departmentTelemetry calls the service and returns value by CLUSTER_ID group ("" when ungrouped).
	departmentTelemetry := func(ctx context.Context, telemetryType api.OrgUnitTelemetryType, q query) map[string]string {
		response, err := departmentApiService.GetDepartmentsTelemetry(ctx, telemetryType,
			resolve(q.clusterId), q.nodepoolName, resolve(q.departmentId), q.groupBy)
		Expect(err).NotTo(HaveOccurred())
		Expect(response.Code).To(Equal(http.StatusOK), "%+v", response.Body)
		telemetry := httpResponseBodyToTelemetryResponse(response)
		Expect(telemetry.Type).To(Equal(string(telemetryType)))
		values := map[string]string{}
		for _, value := range telemetry.Values {
			key := ""
			if len(q.groupBy) > 0 {
				Expect(value.Groups).To(HaveLen(1))
				Expect(value.Groups[0].Key).To(Equal("CLUSTER_ID"))
				key = value.Groups[0].Value
			} else {
				Expect(value.Groups).To(BeEmpty())
			}
			Expect(values).NotTo(HaveKey(key))
			values[key] = value.Value
		}
		return values
	}

	expectTelemetry := func(ctx context.Context, telemetryType api.OrgUnitTelemetryType, q query, expected map[string]string) {
		resolved := map[string]string{}
		for key, value := range expected {
			resolved[resolve(key)] = value
		}
		Expect(departmentTelemetry(ctx, telemetryType, q)).To(Equal(resolved))
	}

	projectTelemetry := func(telemetryType api.OrgUnitTelemetryType, clusterId, nodepoolId, departmentId string) string {
		response, err := projectApiService.GetProjectsTelemetry(ctxA, telemetryType, resolve(clusterId), nodepoolId, resolve(departmentId), "", []string{})
		Expect(err).NotTo(HaveOccurred())
		Expect(response.Code).To(Equal(http.StatusOK))
		telemetry := httpResponseBodyToTelemetryResponse(response)
		Expect(telemetry.Values).To(HaveLen(1))
		return telemetry.Values[0].Value
	}

	pool := func(npId float32, npName string, gpu float64, cpu *float64, memory float64, units api.Units) api.ResourcesNullable {
		return api.ResourcesNullable{
			NodePool: &api.ResourcesNodePool{Id: fmt.Sprint(npId), Name: npName},
			Gpu:      api.ResourcesNullableGpu{Deserved: ptr.To(gpu)},
			Cpu:      &api.ResourcesCpu{Deserved: cpu},
			Memory:   &api.ResourcesMemory{Deserved: ptr.To(memory), Units: units},
		}
	}

	createDepartment := func(ctx context.Context, key, clusterKey string, resources []api.ResourcesNullable) {
		response, err := departmentApiService.CreateDepartment(ctx, api.DepartmentCreationRequest{
			Name:      createDepartmentName(),
			ClusterId: resolve(clusterKey),
			Resources: resources,
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(response.Code).To(Equal(http.StatusCreated), "%+v", response.Body)
		ids[key] = response.Body.(api.Department).Id
	}

	createProject := func(ctx context.Context, key, parentKey, clusterKey string, allocation float64) {
		parentId := resolve(parentKey)
		response, err := projectApiService.CreateProject(ctx, getProjectRequest(createProjectName(), &parentId, resolve(clusterKey), 0))
		Expect(err).NotTo(HaveOccurred())
		Expect(response.Code).To(Equal(http.StatusCreated), "%+v", response.Body)
		ids[key] = response.Body.(api.Project).Id
		response, err = projectApiService.UpdateProjectStatus(ctx, getProjectStatusRequest(allocation, ids[key], resolve(clusterKey)))
		Expect(err).NotTo(HaveOccurred())
		Expect(response.Code).To(Equal(http.StatusOK), "%+v", response.Body)
	}

	// sqlExec runs a fixture-level statement, bypassing the services, and expects it to touch exactly rows rows.
	sqlExec := func(rows int64, statement string, args ...any) {
		result := runaidb.DB().Actual().Exec(statement, args...)
		Expect(result.Error).NotTo(HaveOccurred())
		Expect(result.RowsAffected).To(Equal(rows), statement)
	}

	deleteDepartment := func(ctx context.Context, key string) {
		response, err := departmentApiService.DeleteDepartment(ctx, ids[key])
		Expect(err).NotTo(HaveOccurred())
		Expect(response.Code).To(Equal(http.StatusNoContent), "%+v", response.Body)
		delete(ids, key)
	}

	deleteProject := func(ctx context.Context, key string) {
		response, err := projectApiService.DeleteProject(ctx, ids[key], "", false)
		Expect(err).NotTo(HaveOccurred())
		Expect(response.Code).To(Equal(http.StatusNoContent), "%+v", response.Body)
		delete(ids, key)
	}

	BeforeAll(func() {
		clusterServiceClient := mocks.IClusterClient{}
		clusterServiceClient.On("GetClusterMinimalDataById", mock.Anything, mock.Anything).Return(&clustersOpenapi.ClustersMinimalData{
			Uuid:    ids["cluster1"],
			Version: *clustersOpenapi.NewNullableString(ptr.To(services.ResourcePriorityMinVersion)),
		}, nil)
		clusterServiceClient.On("GetNodePoolsMinimalByCluster", mock.Anything, mock.Anything).Return(&clustersOpenapi.GetNodepoolsMinimal200Response{
			Nodepools: []clustersOpenapi.NodepoolMinimal{
				{Name: defaultNodePoolName, Id: fmt.Sprint(defaultNodePoolId), SchedulingCapabilities: NpSchedCapabilitiesDefault(true, false)},
				{Name: nodePool2Name, Id: fmt.Sprint(nodePool2Id), SchedulingCapabilities: NpSchedCapabilitiesDefault(true, false)},
			},
		}, nil)
		departmentApiService = departments.NewDepartmentApiService(&clusterServiceClient, nil)
		projectApiService = projects.NewProjectApiService(services.ProjectDeletionService{}, &clusterServiceClient, nil)

		createDepartment(ctxA, "d1", "cluster1", []api.ResourcesNullable{
			pool(defaultNodePoolId, defaultNodePoolName, 8, ptr.To(10.0), 1, api.UNITS_GB),
			pool(nodePool2Id, nodePool2Name, 4, ptr.To(5.0), 500, api.UNITS_MIB),
		})
		createDepartment(ctxA, "d2", "cluster1", []api.ResourcesNullable{
			pool(defaultNodePoolId, defaultNodePoolName, 2, nil, 100, api.UNITS_MB),
			pool(nodePool2Id, nodePool2Name, 1, nil, 100, api.UNITS_MB),
		})
		createDepartment(ctxA, "d3", "cluster2", []api.ResourcesNullable{
			pool(defaultNodePoolId, defaultNodePoolName, -1, ptr.To(-1.0), 1, api.UNITS_GB),
			pool(nodePool2Id, nodePool2Name, 2, ptr.To(1.0), 1, api.UNITS_GB),
		})
		createDepartment(ctxA, "d4", "cluster1", []api.ResourcesNullable{})
		createDepartment(ctxB, "dB", "cluster1", []api.ResourcesNullable{
			pool(defaultNodePoolId, defaultNodePoolName, 100, ptr.To(100.0), 100, api.UNITS_GB),
			pool(nodePool2Id, nodePool2Name, 100, ptr.To(100.0), 100, api.UNITS_GB),
		})

		createProject(ctxA, "p1a", "d1", "cluster1", 1)
		createProject(ctxA, "p1b", "d1", "cluster1", 2)
		createProject(ctxA, "p2a", "d2", "cluster1", 0)
		createProject(ctxA, "p3a", "d3", "cluster2", 4)
		createProject(ctxB, "pB", "dB", "cluster1", 50)
	})

	AfterAll(func() {
		// Departments with child projects cannot be deleted, so projects go first.
		for _, orgUnit := range []struct {
			ctx       context.Context
			key       string
			isProject bool
		}{
			{ctxA, "p1a", true}, {ctxA, "p1b", true}, {ctxA, "p2a", true}, {ctxA, "p3a", true}, {ctxB, "pB", true},
			{ctxA, "d1", false}, {ctxA, "d2", false}, {ctxA, "d3", false}, {ctxA, "d4", false}, {ctxB, "dB", false},
		} {
			if _, ok := ids[orgUnit.key]; !ok {
				continue
			}
			if orgUnit.isProject {
				deleteProject(orgUnit.ctx, orgUnit.key)
			} else {
				deleteDepartment(orgUnit.ctx, orgUnit.key)
			}
		}
	})

	DescribeTable("quota follows the department total arithmetic",
		func(telemetryType api.OrgUnitTelemetryType, q query, expected map[string]string) {
			expectTelemetry(readA, telemetryType, q, expected)
		},
		Entry("GPU, no filters: unlimited d3 wins", api.ORGUNITTELEMETRYTYPE_GPU_QUOTA, query{}, map[string]string{"": "-1"}),
		Entry("GPU, cluster1: finite sum of d1 and d2, resource-less d4 adds nothing", api.ORGUNITTELEMETRYTYPE_GPU_QUOTA, query{clusterId: "cluster1"}, map[string]string{"": "15.00"}),
		Entry("GPU, cluster2: finite and unlimited rows give unlimited", api.ORGUNITTELEMETRYTYPE_GPU_QUOTA, query{clusterId: "cluster2"}, map[string]string{"": "-1"}),
		Entry("GPU, grouped by cluster", api.ORGUNITTELEMETRYTYPE_GPU_QUOTA, query{groupBy: []string{"CLUSTER_ID"}},
			map[string]string{"cluster1": "15.00", "cluster2": "-1"}),
		Entry("GPU, np2 on cluster1 only", api.ORGUNITTELEMETRYTYPE_GPU_QUOTA, query{clusterId: "cluster1", nodepoolName: nodePool2Name}, map[string]string{"": "5.00"}),
		Entry("GPU, np2 across clusters: same pool name in both", api.ORGUNITTELEMETRYTYPE_GPU_QUOTA, query{nodepoolName: nodePool2Name}, map[string]string{"": "7.00"}),
		Entry("GPU, d1", api.ORGUNITTELEMETRYTYPE_GPU_QUOTA, query{departmentId: "d1"}, map[string]string{"": "12.00"}),
		Entry("CPU, d2: unset quota is NULL, not unlimited", api.ORGUNITTELEMETRYTYPE_CPU_QUOTA, query{departmentId: "d2"}, map[string]string{"": ""}),
		Entry("CPU, cluster1: finite d1 and unset d2 give NULL", api.ORGUNITTELEMETRYTYPE_CPU_QUOTA, query{clusterId: "cluster1"}, map[string]string{"": ""}),
		Entry("CPU, d1: finite", api.ORGUNITTELEMETRYTYPE_CPU_QUOTA, query{departmentId: "d1"}, map[string]string{"": "15.000"}),
		Entry("CPU, cluster2: unlimited and finite rows give unlimited", api.ORGUNITTELEMETRYTYPE_CPU_QUOTA, query{clusterId: "cluster2"}, map[string]string{"": "-1"}),
		Entry("CPU, np2 on cluster2: finite row only", api.ORGUNITTELEMETRYTYPE_CPU_QUOTA, query{clusterId: "cluster2", nodepoolName: nodePool2Name}, map[string]string{"": "1.000"}),
		Entry("CPU, no filters: NULL wins over unlimited", api.ORGUNITTELEMETRYTYPE_CPU_QUOTA, query{}, map[string]string{"": ""}),
		Entry("CPU, grouped by cluster", api.ORGUNITTELEMETRYTYPE_CPU_QUOTA, query{groupBy: []string{"CLUSTER_ID"}},
			map[string]string{"cluster1": "", "cluster2": "-1"}),
		Entry("memory, d1: 1 GB + 500 Mib in MB", api.ORGUNITTELEMETRYTYPE_MEMORY_QUOTA, query{departmentId: "d1"}, map[string]string{"": "1524.288"}),
		Entry("memory, d2: MB unchanged", api.ORGUNITTELEMETRYTYPE_MEMORY_QUOTA, query{departmentId: "d2"}, map[string]string{"": "200.000"}),
		Entry("memory, grouped by cluster", api.ORGUNITTELEMETRYTYPE_MEMORY_QUOTA, query{groupBy: []string{"CLUSTER_ID"}},
			map[string]string{"cluster1": "1724.288", "cluster2": "2000.000"}),
		Entry("department without resources has no quota", api.ORGUNITTELEMETRYTYPE_GPU_QUOTA, query{departmentId: "d4"}, map[string]string{"": ""}),
		Entry("department without resources has no cluster group", api.ORGUNITTELEMETRYTYPE_GPU_QUOTA,
			query{departmentId: "d4", groupBy: []string{"CLUSTER_ID"}}, map[string]string{}),
		Entry("GPU, cluster1 as uppercase UUID", api.ORGUNITTELEMETRYTYPE_GPU_QUOTA, query{clusterId: strings.ToUpper(ids["cluster1"])}, map[string]string{"": "15.00"}),
		// uuid.Parse accepts the urn form; Postgres does not, so the canonical form must be bound.
		Entry("GPU, cluster1 as urn:uuid", api.ORGUNITTELEMETRYTYPE_GPU_QUOTA, query{clusterId: "urn:uuid:" + ids["cluster1"]}, map[string]string{"": "15.00"}),
		Entry("unknown node pool", api.ORGUNITTELEMETRYTYPE_GPU_QUOTA, query{nodepoolName: "missing"}, map[string]string{"": ""}),
		Entry("unknown cluster, grouped", api.ORGUNITTELEMETRYTYPE_GPU_QUOTA, query{clusterId: uuid.New().String(), groupBy: []string{"CLUSTER_ID"}}, map[string]string{}),
	)

	DescribeTable("allocation sums the department's live child projects",
		func(telemetryType api.OrgUnitTelemetryType, q query, expected map[string]string) {
			expectTelemetry(readA, telemetryType, q, expected)
		},
		Entry("GPU, d1", api.ORGUNITTELEMETRYTYPE_GPU_ALLOCATION, query{departmentId: "d1"}, map[string]string{"": "12.000"}),
		Entry("CPU, d1", api.ORGUNITTELEMETRYTYPE_CPU_ALLOCATION, query{departmentId: "d1"}, map[string]string{"": "12000.000"}),
		Entry("memory, d1", api.ORGUNITTELEMETRYTYPE_MEMORY_ALLOCATION, query{departmentId: "d1"}, map[string]string{"": "1200.000"}),
		Entry("GPU non-preemptible, d1", api.ORGUNITTELEMETRYTYPE_GPU_ALLOCATION_NON_PREEMPTIBLE, query{departmentId: "d1"}, map[string]string{"": "16.000"}),
		Entry("CPU non-preemptible, d1", api.ORGUNITTELEMETRYTYPE_CPU_ALLOCATION_NON_PREEMPTIBLE, query{departmentId: "d1"}, map[string]string{"": "16000.000"}),
		Entry("memory non-preemptible, d1", api.ORGUNITTELEMETRYTYPE_MEMORY_ALLOCATION_NON_PREEMPTIBLE, query{departmentId: "d1"}, map[string]string{"": "1600.000"}),
		Entry("GPU, no filters", api.ORGUNITTELEMETRYTYPE_GPU_ALLOCATION, query{}, map[string]string{"": "26.000"}),
		Entry("GPU, grouped by cluster", api.ORGUNITTELEMETRYTYPE_GPU_ALLOCATION, query{groupBy: []string{"CLUSTER_ID"}},
			map[string]string{"cluster1": "15.000", "cluster2": "11.000"}),
		Entry("GPU, d1 on np2", api.ORGUNITTELEMETRYTYPE_GPU_ALLOCATION, query{departmentId: "d1", nodepoolName: nodePool2Name}, map[string]string{"": "9.000"}),
		Entry("department without projects", api.ORGUNITTELEMETRYTYPE_GPU_ALLOCATION, query{departmentId: "d4"}, map[string]string{"": ""}),
		Entry("children with zero allocation (stored as NULL)", api.ORGUNITTELEMETRYTYPE_GPU_ALLOCATION,
			query{departmentId: "d2", nodepoolName: defaultNodePoolName}, map[string]string{"": ""}),
		// D1: allocation is read from the per-pool resources rows, which is what projects telemetry uses.
		// p2a reports pool statuses only, so its quota_status stays empty while resources.allocated_gpu holds 3.
		// If department allocation is moved to quota_status, this is the expectation that flips.
		Entry("pool-only status still counts for d2", api.ORGUNITTELEMETRYTYPE_GPU_ALLOCATION, query{departmentId: "d2"}, map[string]string{"": "3.000"}),
	)

	DescribeTable("allocation matches projects telemetry for the same filters",
		func(telemetryType api.OrgUnitTelemetryType) {
			for _, q := range []query{{}, {clusterId: "cluster1"}, {departmentId: "d1"}} {
				Expect(departmentTelemetry(readA, telemetryType, q)).To(Equal(map[string]string{
					"": projectTelemetry(telemetryType, q.clusterId, "", q.departmentId),
				}), "filters %+v", q)
			}
			Expect(departmentTelemetry(readA, telemetryType, query{nodepoolName: defaultNodePoolName})).To(Equal(map[string]string{
				"": projectTelemetry(telemetryType, "", fmt.Sprint(defaultNodePoolId), ""),
			}))

			sum := func(q query) float64 {
				value, err := strconv.ParseFloat(departmentTelemetry(readA, telemetryType, q)[""], 64)
				Expect(err).NotTo(HaveOccurred())
				return value
			}
			Expect(sum(query{departmentId: "d1", nodepoolName: defaultNodePoolName}) + sum(query{departmentId: "d1", nodepoolName: nodePool2Name})).
				To(Equal(sum(query{departmentId: "d1"})))
		},
		Entry("GPU", api.ORGUNITTELEMETRYTYPE_GPU_ALLOCATION),
		Entry("CPU", api.ORGUNITTELEMETRYTYPE_CPU_ALLOCATION),
		Entry("memory", api.ORGUNITTELEMETRYTYPE_MEMORY_ALLOCATION),
		Entry("GPU non-preemptible", api.ORGUNITTELEMETRYTYPE_GPU_ALLOCATION_NON_PREEMPTIBLE),
		Entry("CPU non-preemptible", api.ORGUNITTELEMETRYTYPE_CPU_ALLOCATION_NON_PREEMPTIBLE),
		Entry("memory non-preemptible", api.ORGUNITTELEMETRYTYPE_MEMORY_ALLOCATION_NON_PREEMPTIBLE),
	)

	DescribeTable("a caller only sees departments visible to them",
		func(ctxKey string, scopes *authorization_api.PermittedScopes, gpuQuota, cpuQuota, gpuAllocation string) {
			ctx := scopedCtx(map[string]context.Context{"A": ctxA, "B": ctxB}[ctxKey], scopes)
			expectTelemetry(ctx, api.ORGUNITTELEMETRYTYPE_GPU_QUOTA, query{}, map[string]string{"": gpuQuota})
			expectTelemetry(ctx, api.ORGUNITTELEMETRYTYPE_CPU_QUOTA, query{}, map[string]string{"": cpuQuota})
			expectTelemetry(ctx, api.ORGUNITTELEMETRYTYPE_GPU_ALLOCATION, query{}, map[string]string{"": gpuAllocation})
		},
		Entry("tenant scope: the whole tenant", "A", &authorization_api.PermittedScopes{Tenants: []string{tenantA}}, "-1", "", "26.000"),
		Entry("department scope", "A", &authorization_api.PermittedScopes{Departments: []string{"d1"}}, "12.00", "15.000", "12.000"),
		Entry("cluster scope", "A", &authorization_api.PermittedScopes{Clusters: []string{"cluster2"}}, "-1", "-1", "11.000"),
		Entry("disjoint department and cluster scopes: union", "A",
			&authorization_api.PermittedScopes{Departments: []string{"d1"}, Clusters: []string{"cluster2"}}, "-1", "-1", "23.000"),
		Entry("overlapping department and cluster scopes: d1 counted once", "A",
			&authorization_api.PermittedScopes{Departments: []string{"d1"}, Clusters: []string{"cluster1"}}, "15.00", "", "15.000"),
		Entry("project-only scope sees no department", "A", &authorization_api.PermittedScopes{Projects: []string{"p1a"}}, "", "", ""),
		Entry("empty scopes", "A", &authorization_api.PermittedScopes{}, "", "", ""),
		Entry("system-only scope does not widen to the tenant", "A", &authorization_api.PermittedScopes{System: ptr.To(true)}, "", "", ""),
		Entry("tenant B sees only its own department", "B", &authorization_api.PermittedScopes{Tenants: []string{tenantB}}, "200.00", "200.000", "103.000"),
	)

	// expectJSONError checks the serialized error: JSON media type, an api.Error body whose code matches the status, and a message.
	expectJSONError := func(recorder *httptest.ResponseRecorder, status int) {
		Expect(recorder.Code).To(Equal(status), recorder.Body.String())
		Expect(recorder.Header().Get("Content-Type")).To(HavePrefix("application/json"))
		var apiError api.Error
		Expect(json.Unmarshal(recorder.Body.Bytes(), &apiError)).To(Succeed(), recorder.Body.String())
		Expect(apiError.Code).To(BeEquivalentTo(status))
		Expect(apiError.Message).NotTo(BeEmpty())
	}

	// Departments are organizational resources, so authorization always supplies scopes; their absence is a fault, not a tenant-wide grant.
	DescribeTable("fails closed without an authorization result",
		func(ctx context.Context) {
			response, err := departmentApiService.GetDepartmentsTelemetry(ctx, api.ORGUNITTELEMETRYTYPE_GPU_QUOTA, "", "", "", nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(response.Code).To(Equal(http.StatusServiceUnavailable), "%+v", response.Body)
			Expect(response.Body).To(BeAssignableToTypeOf(api.Error{}))
			Expect(response.Body.(api.Error).Code).To(BeEquivalentTo(http.StatusServiceUnavailable))
		},
		Entry("no scopes in the context", ctxA),
		Entry("typed nil scopes", context.WithValue(ctxA, authorization_utils.PermittedScopesKey, (*authorization_api.PermittedScopes)(nil))),
	)

	DescribeTable("the HTTP endpoint validates its query",
		func(rawQuery string, expectedStatus int) {
			request := httptest.NewRequest(http.MethodGet, "/api/v1/org-unit/departments/telemetry?"+rawQuery, nil).WithContext(readA)
			recorder := httptest.NewRecorder()
			api.NewDepartmentsAPIController(departmentApiService).GetDepartmentsTelemetry(recorder, request)
			if expectedStatus != http.StatusOK {
				expectJSONError(recorder, expectedStatus)
				return
			}
			Expect(recorder.Code).To(Equal(expectedStatus), recorder.Body.String())
			var body map[string]any
			Expect(json.Unmarshal(recorder.Body.Bytes(), &body)).To(Succeed())
			Expect(body).To(HaveKey("type"))
			Expect(body).To(HaveKey("timestamp"))
			Expect(body).To(HaveKey("values"))
		},
		Entry("missing telemetryType", "", http.StatusBadRequest),
		Entry("unknown telemetryType", "telemetryType=BOGUS", http.StatusBadRequest),
		Entry("internal-only telemetryType", "telemetryType=PROJECTS_COUNT", http.StatusBadRequest),
		Entry("project groupBy", "telemetryType=GPU_QUOTA&groupBy=ProjectId", http.StatusBadRequest),
		Entry("non-numeric departmentId", "telemetryType=GPU_QUOTA&departmentId=abc", http.StatusBadRequest),
		Entry("departmentId overflowing bigint", "telemetryType=GPU_QUOTA&departmentId=9223372036854775808", http.StatusBadRequest),
		Entry("clusterId that is not a UUID", "telemetryType=GPU_QUOTA&clusterId=not-a-uuid", http.StatusBadRequest),
		Entry("clusterId with an extra digit", "telemetryType=GPU_QUOTA&clusterId="+uuid.New().String()+"0", http.StatusBadRequest),
		Entry("uppercase clusterId", "telemetryType=GPU_QUOTA&clusterId="+strings.ToUpper(uuid.New().String()), http.StatusOK),
		Entry("urn:uuid clusterId", "telemetryType=GPU_QUOTA&clusterId=urn:uuid:"+uuid.New().String(), http.StatusOK),
		Entry("braced clusterId", "telemetryType=GPU_QUOTA&clusterId={"+uuid.New().String()+"}", http.StatusOK),
		// uuid.Parse strips any 38-byte wrapper without checking it is braces.
		Entry("clusterId wrapped in arbitrary characters", "telemetryType=GPU_QUOTA&clusterId=x"+uuid.New().String()+"y", http.StatusBadRequest),
		// Postgres TEXT rejects NUL and invalid UTF-8 as a 500.
		Entry("nodepoolName with NUL", "telemetryType=GPU_QUOTA&nodepoolName=a%00b", http.StatusBadRequest),
		Entry("nodepoolName with invalid UTF-8", "telemetryType=GPU_QUOTA&nodepoolName=%FF", http.StatusBadRequest),
		// The shared error loader maps any error text containing "record not found" to 404; user input must not reach it.
		Entry("telemetryType echoing a not-found phrase", "telemetryType=record%20not%20found", http.StatusBadRequest),
		Entry("groupBy echoing a not-found phrase", "telemetryType=GPU_QUOTA&groupBy=record%20not%20found", http.StatusBadRequest),
		Entry("departmentId echoing a not-found phrase", "telemetryType=GPU_QUOTA&departmentId=record%20not%20found", http.StatusBadRequest),
		Entry("clusterId echoing a not-found phrase", "telemetryType=GPU_QUOTA&clusterId=record%20not%20found", http.StatusBadRequest),
		Entry("valid departmentId and clusterId", "telemetryType=GPU_QUOTA&departmentId=1&clusterId="+uuid.New().String(), http.StatusOK),
		Entry("too many groups", "telemetryType=GPU_QUOTA&groupBy=CLUSTER_ID,CLUSTER_ID,CLUSTER_ID", http.StatusBadRequest),
		Entry("empty groupBy", "telemetryType=GPU_QUOTA&groupBy=", http.StatusOK),
		Entry("grouped by cluster", "telemetryType=GPU_ALLOCATION&groupBy=CLUSTER_ID", http.StatusOK),
	)

	It("returns CLUSTER_ID groups over HTTP", func() {
		request := httptest.NewRequest(http.MethodGet, "/api/v1/org-unit/departments/telemetry?telemetryType=GPU_QUOTA&groupBy=CLUSTER_ID", nil).WithContext(readA)
		recorder := httptest.NewRecorder()
		api.NewDepartmentsAPIController(departmentApiService).GetDepartmentsTelemetry(recorder, request)
		Expect(recorder.Code).To(Equal(http.StatusOK), recorder.Body.String())
		var telemetry api.TelemetryResponse
		Expect(json.Unmarshal(recorder.Body.Bytes(), &telemetry)).To(Succeed())
		Expect(telemetry.Type).To(Equal(string(api.ORGUNITTELEMETRYTYPE_GPU_QUOTA)))
		Expect(telemetry.Values).To(HaveLen(2))
		for _, value := range telemetry.Values {
			Expect(value.Groups).To(HaveLen(1))
			Expect(value.Groups[0].Key).To(Equal("CLUSTER_ID"))
		}
	})

	It("returns a JSON 500 when the database query fails", func() {
		cancelled, cancel := context.WithCancel(readA)
		cancel()
		request := httptest.NewRequest(http.MethodGet, "/api/v1/org-unit/departments/telemetry?telemetryType=GPU_QUOTA", nil).WithContext(cancelled)
		recorder := httptest.NewRecorder()
		api.NewDepartmentsAPIController(departmentApiService).GetDepartmentsTelemetry(recorder, request)
		expectJSONError(recorder, http.StatusInternalServerError)
	})

	// Through the real router: the mock middleware installs a d1-only scope, as authorization would for a d1 viewer,
	// denies, or passes the request on without an authorization result.
	DescribeTable("serves the registered route through its authorization middleware",
		func(middleware string, expectedStatus int, cluster1Quota string) {
			authMock := &auth_mocks.IAuthorizationClient{}
			// Routes() wraps every department route; only department/read/false, which telemetry uses, gets the test behaviour.
			authMock.On("AuthorizeMiddleware", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(
				func(next http.Handler, resourceType, action string, hasResourceId bool, _ string) http.HandlerFunc {
					if resourceType != "department" || action != "read" || hasResourceId {
						return next.ServeHTTP
					}
					return func(w http.ResponseWriter, r *http.Request) {
						switch middleware {
						case "deny":
							http.Error(w, "forbidden", http.StatusForbidden)
							return
						case "no scopes":
							next.ServeHTTP(w, r)
							return
						}
						scopes := &authorization_api.PermittedScopes{Departments: []string{ids["d1"]}}
						next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), authorization_utils.PermittedScopesKey, scopes)))
					}
				})
			authorization_client.SetMockAuthorizationClient(authMock)
			DeferCleanup(SetAuthMock)

			request := httptest.NewRequest(http.MethodGet, "/api/v1/org-unit/departments/telemetry?telemetryType=GPU_QUOTA&groupBy=CLUSTER_ID", nil).WithContext(ctxA)
			recorder := httptest.NewRecorder()
			api.NewRouter(api.NewDepartmentsAPIController(departmentApiService)).ServeHTTP(recorder, request)
			Expect(recorder.Code).To(Equal(expectedStatus), recorder.Body.String())
			switch middleware {
			case "deny": // the body comes from the mock middleware, not the service
				return
			case "no scopes":
				expectJSONError(recorder, expectedStatus)
				return
			}
			var telemetry api.TelemetryResponse
			Expect(json.Unmarshal(recorder.Body.Bytes(), &telemetry)).To(Succeed())
			values := map[string]string{}
			for _, value := range telemetry.Values {
				Expect(value.Groups).To(HaveLen(1))
				values[value.Groups[0].Value] = value.Value
			}
			Expect(values).To(Equal(map[string]string{ids["cluster1"]: cluster1Quota}))
		},
		Entry("d1 scope sees only d1's cluster quota", "d1 scope", http.StatusOK, "12.00"),
		Entry("denied by authorization", "deny", http.StatusForbidden, ""),
		Entry("passed through without permitted scopes", "no scopes", http.StatusServiceUnavailable, ""),
	)

	// The specs below change fixture rows directly and restore them with DeferCleanup, so they are order-independent.
	softDelete := func(table, key string) {
		sqlExec(1, "UPDATE "+table+" SET deleted_at = NOW() WHERE id = ?", ids[key])
		DeferCleanup(sqlExec, int64(1), "UPDATE "+table+" SET deleted_at = NULL WHERE id = ?", ids[key])
	}

	It("drops a deleted project's allocation and keeps the department quota", func() {
		softDelete("project", "p1b")
		expectTelemetry(readA, api.ORGUNITTELEMETRYTYPE_GPU_ALLOCATION, query{departmentId: "d1"}, map[string]string{"": "5.000"})
		expectTelemetry(readA, api.ORGUNITTELEMETRYTYPE_GPU_QUOTA, query{departmentId: "d1"}, map[string]string{"": "12.00"})
	})

	It("drops a deleted department's quota and allocation", func() {
		softDelete("department", "d2")
		expectTelemetry(readA, api.ORGUNITTELEMETRYTYPE_GPU_QUOTA, query{clusterId: "cluster1"}, map[string]string{"": "12.00"})
		expectTelemetry(readA, api.ORGUNITTELEMETRYTYPE_CPU_QUOTA, query{clusterId: "cluster1"}, map[string]string{"": "15.000"})
		expectTelemetry(readA, api.ORGUNITTELEMETRYTYPE_GPU_ALLOCATION, query{clusterId: "cluster1"}, map[string]string{"": "12.000"})
	})

	It("ignores deleted resources rows", func() {
		for _, table := range []string{"project", "department"} {
			statement := fmt.Sprintf(`UPDATE resources SET deleted_at = %%s WHERE node_pool_name = ? AND org_unit_data_id = (SELECT org_unit_data_id FROM %s WHERE id = ?)`, table)
			key := map[string]string{"project": "p1a", "department": "d1"}[table]
			sqlExec(1, fmt.Sprintf(statement, "NOW()"), nodePool2Name, ids[key])
			DeferCleanup(sqlExec, int64(1), fmt.Sprintf(statement, "NULL"), nodePool2Name, ids[key])
		}
		expectTelemetry(readA, api.ORGUNITTELEMETRYTYPE_GPU_ALLOCATION, query{departmentId: "d1"}, map[string]string{"": "8.000"})
		expectTelemetry(readA, api.ORGUNITTELEMETRYTYPE_GPU_QUOTA, query{departmentId: "d1"}, map[string]string{"": "8.00"})
	})

	It("adds a new project's allocation and drops it after API deletion", func() {
		// Registered first so a failure inside createProject after the insert still cleans up; deleteProject drops the key, disabling it.
		DeferCleanup(func() {
			if _, ok := ids["p1c"]; ok {
				deleteProject(ctxA, "p1c")
			}
		})
		createProject(ctxA, "p1c", "d1", "cluster1", 3)
		expectTelemetry(readA, api.ORGUNITTELEMETRYTYPE_GPU_ALLOCATION, query{departmentId: "d1"}, map[string]string{"": "21.000"})
		deleteProject(ctxA, "p1c")
		expectTelemetry(readA, api.ORGUNITTELEMETRYTYPE_GPU_ALLOCATION, query{departmentId: "d1"}, map[string]string{"": "12.000"})
	})

	It("counts only children in the department's tenant and cluster", func() {
		// parent_id is only a foreign key; nothing in the schema stops a project row from naming a parent in another tenant or cluster.
		for _, key := range []string{"pB", "p3a"} {
			parentKey := map[string]string{"pB": "dB", "p3a": "d3"}[key]
			sqlExec(1, "UPDATE project SET parent_id = ? WHERE id = ?", ids["d1"], ids[key])
			DeferCleanup(sqlExec, int64(1), "UPDATE project SET parent_id = ? WHERE id = ?", ids[parentKey], ids[key])
		}
		expectTelemetry(readA, api.ORGUNITTELEMETRYTYPE_GPU_ALLOCATION, query{departmentId: "d1"}, map[string]string{"": "12.000"})
		expectTelemetry(readA, api.ORGUNITTELEMETRYTYPE_GPU_ALLOCATION, query{groupBy: []string{"CLUSTER_ID"}},
			map[string]string{"cluster1": "15.000"})
	})

	It("rounds memory quota per department like department_status_view", func() {
		for _, key := range []string{"r1", "r2"} {
			createDepartment(ctxA, key, "cluster3", []api.ResourcesNullable{
				pool(defaultNodePoolId, defaultNodePoolName, 1, ptr.To(1.0), 1, api.UNITS_MIB),
			})
			DeferCleanup(deleteDepartment, ctxA, key)
		}
		// Each department is 1.048576 MB, rounded to 1.049; summing before rounding would give 2.097.
		expectTelemetry(readA, api.ORGUNITTELEMETRYTYPE_MEMORY_QUOTA, query{clusterId: "cluster3"}, map[string]string{"": "2.098"})
	})
})
