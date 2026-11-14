<!--
  SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
  SPDX-License-Identifier: Apache-2.0
-->

<template>
  <q-banner v-if="unavailable || failure" class="pvc-provisioning-notice bg-orange-1 text-b-body1">
    <div class="row no-wrap items-center">
      <q-icon class="ph-bold ph-warning-circle" color="warning" size="20px" />
      <div v-if="unavailable" class="q-ml-md">Provisioning history is unavailable</div>
      <div v-else-if="failure" class="q-ml-md">
        <div>Provisioning failed: {{ failure.spec.event?.message }}</div>
        <div class="text-caption">{{ dateUtil.dateAndTimeFormat(new Date(failure.meta.creationTimestamp)) }}</div>
      </div>
    </div>
  </q-banner>
</template>

<script setup lang="ts">
import { ref, watch } from "vue";
import type { HistoryRecord } from "@/swagger-models/assets-service-client";
import { dataSourceService } from "@/services/control-plane/data-source.service/data-source.service";
import { assetsUtil } from "@/utils/assets.util/assets.util";
import { dateUtil } from "@/utils/date.util";

defineOptions({ name: "pvc-provisioning-notice" });

const props = defineProps<{ pvcId: string }>();

const failure = ref<HistoryRecord | null>(null);
const unavailable = ref(false);
let latestRequest = 0;

// A failure counts only until a later record shows the claim got provisioned.
function getLatestProvisioningFailure(records: HistoryRecord[]): HistoryRecord | null {
  const byTime = [...records].sort(
    (a, b) => new Date(a.meta.creationTimestamp).getTime() - new Date(b.meta.creationTimestamp).getTime(),
  );
  let latest: HistoryRecord | null = null;
  for (const record of byTime) {
    if (assetsUtil.isPhaseUpdateRecordType(record)) {
      if (record.spec.phaseUpdate?.phase === "Bound") latest = null;
    } else if (record.spec.event?.reason === "ProvisioningFailed") {
      latest = record;
    } else if (record.spec.event?.reason === "ProvisioningSucceeded") {
      latest = null;
    }
  }
  return latest;
}

async function load(pvcId: string): Promise<void> {
  const request = ++latestRequest;
  failure.value = null;
  unavailable.value = false;
  try {
    const records = await dataSourceService.loadPvcEvents(pvcId);
    if (request === latestRequest) failure.value = getLatestProvisioningFailure(records);
  } catch {
    if (request === latestRequest) unavailable.value = true;
  }
}

watch(() => props.pvcId, load, { immediate: true });
</script>
