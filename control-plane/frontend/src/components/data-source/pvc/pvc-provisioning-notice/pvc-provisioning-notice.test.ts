/*
 * SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
 * SPDX-License-Identifier: Apache-2.0
 */

import { flushPromises, mount } from "@vue/test-utils";
import { afterEach, describe, expect, it, vi } from "vitest";
import { Quasar } from "quasar";
import PvcProvisioningNotice from "./pvc-provisioning-notice.vue";
import { dataSourceService } from "@/services/control-plane/data-source.service/data-source.service";
import type { HistoryRecord } from "@/swagger-models/assets-service-client";

function failed(message: string): HistoryRecord[] {
  return [
    {
      meta: { creationTimestamp: "2026-11-13T12:00:00Z", type: "Event" },
      spec: {
        event: {
          createdAt: "2026-11-13T12:00:00Z",
          type: "Warning",
          clusterId: "cluster-1",
          reason: "ProvisioningFailed",
          message,
        },
      },
    },
  ];
}

describe("pvc-provisioning-notice.vue", () => {
  afterEach(() => {
    vi.restoreAllMocks();
  });

  it("drops the previous PVC's failure as soon as another PVC is selected, even if its history arrives late", async () => {
    let resolveFirst: (records: HistoryRecord[]) => void = () => undefined;
    vi.spyOn(dataSourceService, "loadPvcEvents").mockImplementation((pvcId: string) =>
      pvcId === "pvc-a" ? new Promise((resolve) => (resolveFirst = resolve)) : new Promise(() => undefined),
    );
    const wrapper = mount(PvcProvisioningNotice, {
      global: { plugins: [Quasar] },
      props: { pvcId: "pvc-a" },
    });

    await wrapper.setProps({ pvcId: "pvc-b" });
    resolveFirst(failed("failure of pvc-a"));
    await flushPromises();

    expect(wrapper.text()).not.toContain("failure of pvc-a");
  });

  it("clears the previous PVC's notice when another PVC is selected", async () => {
    vi.spyOn(dataSourceService, "loadPvcEvents").mockImplementation((pvcId: string) =>
      pvcId === "pvc-a" ? Promise.resolve(failed("failure of pvc-a")) : new Promise(() => undefined),
    );
    const wrapper = mount(PvcProvisioningNotice, {
      global: { plugins: [Quasar] },
      props: { pvcId: "pvc-a" },
    });
    await flushPromises();
    expect(wrapper.text()).toContain("failure of pvc-a");

    await wrapper.setProps({ pvcId: "pvc-b" });

    expect(wrapper.text()).not.toContain("failure of pvc-a");
  });
});
