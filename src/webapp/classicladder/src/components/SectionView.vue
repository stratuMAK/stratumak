<!--
  Copyright (C) 2026 Sascha Ittner <sascha.ittner@modusoft.de>
  SPDX-License-Identifier: GPL-2.0-or-later
-->
<script setup lang="ts">
// The section display — 2.9's, which draws whichever section is selected in
// whichever language that section is written in.
//
// Ladder and sequential were two top-level tabs here, so a program with a chart
// offered the choice twice: once in the section tabs, which then said to go and
// use the other tab, and once in the tab bar. A section's language is a
// property of the section, not a mode of the application.
import { computed } from 'vue';
import LadderRung from './LadderRung.vue';
import RungEditor from './RungEditor.vue';
import SfcView from './SfcView.vue';
import SfcEditor from './SfcEditor.vue';
import { SectionLanguage } from '../generated/classicladder_client';
import { ladderStore, sectionRungs, usedSections } from '../stores/ladder';
import { liveStore, cellsOf } from '../stores/live';
import { sfcStore } from '../stores/sfc';

const state = ladderStore.state;

const rungs = computed(() => sectionRungs(state.activeSection));
const sections = computed(() => usedSections());
const activeSection = computed(() => state.program?.sections[state.activeSection] ?? null);

async function addRungAfter(index: number) {
  await ladderStore.insertRungAfter(index);
}

async function removeRung(index: number) {
  if (!window.confirm(`Delete rung ${index}? This cannot be undone.`)) return;
  await ladderStore.deleteRung(index);
}
</script>

<template>
  <div class="ladder-view">
    <!-- Section tabs -->
    <div class="section-tabs" v-if="sections.length > 0">
      <button
        v-for="sec in sections"
        :key="sec.index"
        :class="{ active: state.activeSection === sec.index }"
        @click="ladderStore.setActiveSection(sec.index)"
      >
        {{ sec.name || `Section ${sec.index}` }}
        <span class="lang-badge">{{ sec.language === SectionLanguage.LADDER ? 'LD' : 'SFC' }}</span>
        <span class="sr-badge" v-if="sec.subRoutineNumber >= 0">SR{{ sec.subRoutineNumber }}</span>
      </button>
    </div>

    <!-- A sequential section is a chart; a ladder section is its rungs. The
         chart shown here is the one the controller is running, as with a rung:
         the draft lives in the dialog. -->
    <template v-if="activeSection?.language === SectionLanguage.SEQUENTIAL">
      <div class="chart-header">
        <span class="chart-page">Chart page {{ activeSection.sequentialPage }}</span>
        <button :disabled="state.busy"
                @click="sfcStore.beginEdit(activeSection.sequentialPage)">Edit chart</button>
      </div>
      <SfcView :page="activeSection.sequentialPage" />
    </template>

    <!-- Ladder content. The rung being edited is shown here as the controller
         still has it; the draft lives in the dialog. -->
    <div class="rungs-container" v-else-if="rungs.length > 0">
      <div v-for="entry in rungs" :key="entry.index" class="rung-slot">
        <LadderRung
          :rung="entry.rung"
          :rung-index="entry.index"
          :symbols="state.symbolMap"
          :cells="cellsOf(entry.index)"
        >
          <template #header>
            <div class="rung-header">
              <span class="rung-num">{{ entry.index }}</span>
              <span class="rung-label" v-if="entry.rung.label">{{ entry.rung.label }}</span>
              <span class="rung-comment" v-if="entry.rung.comment">{{ entry.rung.comment }}</span>
              <span class="rung-actions">
                <button :disabled="state.busy" @click="ladderStore.beginEdit(entry.index)">Edit</button>
                <button :disabled="state.busy" @click="addRungAfter(entry.index)"
                        title="Insert an empty rung below this one">+ Rung</button>
                <button class="danger" :disabled="state.busy" @click="removeRung(entry.index)"
                        title="Delete this rung">Delete</button>
              </span>
            </div>
          </template>
        </LadderRung>
      </div>
    </div>

    <div v-else class="empty-state">
      <p v-if="!state.program">Loading program…</p>
      <p v-else>No rungs in this section.</p>
    </div>

    <p class="stale-note" v-if="state.program && !liveStore.state.connected">
      Not connected to the controller — nothing is shown live.
    </p>

    <RungEditor v-if="state.editRung >= 0 && state.draft" />
    <SfcEditor v-if="sfcStore.state.draft" />
  </div>
</template>

<style scoped>
.ladder-view {
  display: flex;
  flex-direction: column;
  height: 100%;
}

.section-tabs {
  display: flex;
  gap: 2px;
  padding: 0 0 8px;
  border-bottom: 1px solid #45475a;
  margin-bottom: 8px;
  flex-wrap: wrap;
}

.section-tabs button {
  background: #1e1e2e;
  border: 1px solid #45475a;
  color: #a6adc8;
  padding: 4px 12px;
  border-radius: 4px;
  cursor: pointer;
  font-size: 12px;
  display: flex;
  align-items: center;
  gap: 6px;
}

.section-tabs button.active {
  background: #313244;
  color: #cdd6f4;
  border-color: #89b4fa;
}

.lang-badge, .sr-badge {
  font-size: 9px;
  padding: 1px 4px;
  border-radius: 3px;
  background: #45475a;
  color: #cba6f7;
  font-weight: 600;
}
.sr-badge { color: #f9e2af; }

.chart-header {
  display: flex;
  align-items: center;
  gap: 8px;
  padding: 0 2px 6px;
  font-size: 11px;
}

.chart-page { color: #a6adc8; }

.chart-header button {
  margin-left: auto;
  background: #313244;
  border: 1px solid #45475a;
  color: #cdd6f4;
  padding: 2px 8px;
  border-radius: 3px;
  cursor: pointer;
  font-size: 11px;
}

.chart-header button:hover { background: #45475a; }
.chart-header button:disabled { opacity: 0.4; cursor: default; }

.rungs-container {
  flex: 1;
  overflow-y: auto;
  padding-right: 4px;
}

.rung-header {
  display: flex;
  align-items: center;
  gap: 8px;
  padding: 4px 8px;
  background: #1e1e2e;
  border-bottom: 1px solid #45475a;
  font-size: 11px;
}

.rung-num { font-weight: 700; color: #89b4fa; min-width: 24px; }
.rung-label { color: #a6e3a1; font-weight: 600; }
.rung-comment { color: #a6adc8; font-style: italic; }

.rung-actions {
  margin-left: auto;
  display: flex;
  gap: 4px;
}

.rung-actions button {
  background: #313244;
  border: 1px solid #45475a;
  color: #cdd6f4;
  padding: 2px 8px;
  border-radius: 3px;
  cursor: pointer;
  font-size: 11px;
}

.rung-actions button:hover { background: #45475a; }
.rung-actions button:disabled { opacity: 0.4; cursor: default; }
.rung-actions button.danger { color: #f38ba8; }

.empty-state {
  display: flex;
  align-items: center;
  justify-content: center;
  height: 200px;
  color: #a6adc8;
}

.stale-note {
  font-size: 11px;
  color: #f9e2af;
  padding: 6px 2px 0;
}
</style>
