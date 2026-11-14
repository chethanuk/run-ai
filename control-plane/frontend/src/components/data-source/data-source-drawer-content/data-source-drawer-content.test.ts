/*
 * SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
 * SPDX-License-Identifier: Apache-2.0
 */

import { flushPromises, mount } from "@vue/test-utils";
import { afterEach, describe, expect, it, vi } from "vitest";
import { setActivePinia } from "pinia";
import { createTestingPinia } from "@pinia/testing";
import { Quasar } from "quasar";
import DataSourceDrawerContent from "./data-source-drawer-content.vue";
import { dataSourceService } from "@/services/control-plane/data-source.service/data-source.service";
import { useClusterStore } from "@/stores/cluster.store";
import type { DatasourceListResponseEntry, HistoryRecord } from "@/swagger-models/assets-service-client";

const pinia = createTestingPinia({ createSpy: vi.fn });
setActivePinia(pinia);

const MISSING_CLASS_MESSAGE = 'storageclass.storage.k8s.io "workshop-intentionally-missing" not found';

const pendingPvc = {
  meta: {
    id: "pvc-1",
    name: "big-pvc",
    kind: "pvc",
    clusterId: "cluster-1",
    createdAt: "2026-11-10T12:00:00Z",
  },
  spec: {
    pvc: {
      claimInfo: { size: "100Ti", storageClass: null, accessModes: { readWriteOnce: true } },
    },
  },
} as unknown as DatasourceListResponseEntry;

function event(at: string, reason: string, message: string): HistoryRecord {
  return {
    meta: { creationTimestamp: at, type: "Event" },
    spec: { event: { createdAt: at, type: "Warning", clusterId: "cluster-1", reason, message } },
  };
}

function phase(at: string, phaseName: string): HistoryRecord {
  return {
    meta: { creationTimestamp: at, type: "PhaseUpdate" },
    spec: { phaseUpdate: { phase: phaseName, phaseMessage: "" } },
  };
}

type Row = {
  name: string;
  supportsHistory: boolean;
  history: HistoryRecord[] | Error;
  shows: string[];
  hides: string[];
};

const rows: Row[] = [
  {
    name: "shows the provider message and time of a provisioning failure",
    supportsHistory: true,
    history: [event("2026-11-13T12:00:00Z", "ProvisioningFailed", MISSING_CLASS_MESSAGE)],
    shows: [MISSING_CLASS_MESSAGE, "13/11/2026"],
    hides: [],
  },
  {
    name: "renders markup in the provider message as plain text",
    supportsHistory: true,
    history: [event("2026-11-13T12:00:00Z", "ProvisioningFailed", "<b>x</b> quota exceeded")],
    shows: ["<b>x</b> quota exceeded"],
    hides: [],
  },
  {
    name: "shows only the latest failure whatever order the records arrive in",
    supportsHistory: true,
    history: [
      event("2026-11-13T12:05:00Z", "ProvisioningFailed", "latest failure"),
      event("2026-11-13T12:00:00Z", "ProvisioningFailed", "older failure"),
    ],
    shows: ["latest failure"],
    hides: ["older failure"],
  },
  {
    name: "shows no failure once provisioning later succeeded",
    supportsHistory: true,
    history: [
      event("2026-11-13T12:05:00Z", "ProvisioningSucceeded", "provisioned volume"),
      event("2026-11-13T12:00:00Z", "ProvisioningFailed", MISSING_CLASS_MESSAGE),
    ],
    shows: [],
    hides: [MISSING_CLASS_MESSAGE],
  },
  {
    name: "shows no failure once the claim later became Bound",
    supportsHistory: true,
    history: [
      event("2026-11-13T12:00:00Z", "ProvisioningFailed", MISSING_CLASS_MESSAGE),
      phase("2026-11-13T12:05:00Z", "Bound"),
    ],
    shows: [],
    hides: [MISSING_CLASS_MESSAGE],
  },
  {
    name: "says the provisioning history is unavailable when it cannot be loaded",
    supportsHistory: true,
    history: new Error("history service down"),
    shows: ["unavailable"],
    hides: [],
  },
  {
    name: "shows no failure notice on clusters without PVC event history",
    supportsHistory: false,
    history: [event("2026-11-13T12:00:00Z", "ProvisioningFailed", MISSING_CLASS_MESSAGE)],
    shows: [],
    hides: [MISSING_CLASS_MESSAGE],
  },
];

describe("data-source-drawer-content.vue", () => {
  afterEach(() => {
    vi.restoreAllMocks();
  });

  it.each(rows)("details tab of a pending PVC $name", async ({ supportsHistory, history, shows, hides }) => {
    const clusterStore = useClusterStore(pinia);
    clusterStore.isClusterVersionSufficient = vi.fn().mockReturnValue(supportsHistory);
    const loadPvcEvents = vi.spyOn(dataSourceService, "loadPvcEvents").mockImplementation(async () => {
      if (history instanceof Error) throw history;
      return history;
    });

    const wrapper = mount(DataSourceDrawerContent, {
      global: {
        plugins: [Quasar, pinia],
        directives: { clickOutside: vi.fn() },
        stubs: { PvcEventHistoryTab: true },
      },
      props: { dataSource: pendingPvc },
    });
    await flushPromises();

    const detailsText = wrapper.text();
    for (const text of shows) expect(detailsText).toContain(text);
    for (const text of hides) expect(detailsText).not.toContain(text);
    expect(wrapper.find("b").exists()).toBe(false);
    if (!supportsHistory) expect(loadPvcEvents).not.toHaveBeenCalled();
  });
});
