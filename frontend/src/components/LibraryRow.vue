<script setup lang="ts">
import { computed } from 'vue'
import type { LibraryItem } from '../api/types.ts'
import { bytes, bitrate, date, formatVersion, purchaseDate } from '../i18n/format.ts'
import { t, errorText } from '../i18n/index.ts'
import AppCell from './AppCell.vue'
import Icon from './Icon.vue'
import StoreTagList from './StoreTagList.vue'
import TableRow from './TableRow.vue'

const props = defineProps<{
  row: LibraryItem
  marked: boolean
  busy: boolean
  canceling: boolean
  canRetry?: boolean
  retrying?: boolean
}>()
defineEmits<{ toggle: []; cancel: []; retry: []; activate: [] }>()
const version = computed(() => formatVersion(props.row.version, props.row.minimumOs, ''))
const moreVersions = computed(() =>
  (props.row.versionCount ?? 1) > 1 ? t.value.andMore((props.row.versionCount ?? 1) - 1) : '',
)
const releaseDate = computed(() => (props.row.releasedAt ? purchaseDate(props.row.releasedAt) : ''))
const size = computed(() => bytes(props.row.status === 'done' ? props.row.size : props.row.total))
const bundleHint = computed(() =>
  props.row.status !== 'done' &&
  props.row.productId &&
  props.row.bundleName &&
  props.row.bundleName !== props.row.name
    ? props.row.bundleName
    : '',
)
const progress = computed(() =>
  props.row.total > 0
    ? Math.min(100, Math.max(0, (props.row.received / props.row.total) * 100))
    : undefined,
)
const status = computed(() => {
  const labels: Record<string, string> = {
    preparing: t.value.preparing,
    canceling: t.value.canceling,
    queued: t.value.waiting,
    downloading: t.value.downloading,
    done: t.value.readyToHost,
    failed: t.value.failed,
    canceled: t.value.canceled,
  }
  return labels[props.row.status] ?? props.row.status
})
const errorDetail = computed(() => {
  if (!props.row.error) return ''
  if (props.row.status === 'failed' && props.row.error === 'download_failed') return ''
  return errorText(props.row.error)
})
</script>

<template>
  <TableRow
    selection
    selectable
    :activatable="row.status === 'done'"
    :selected="marked"
    :disabled="busy"
    :label="row.name"
    @toggle="$emit('toggle')"
    @activate="$emit('activate')"
  >
    <AppCell :app="row">
      <span v-if="bundleHint" class="app-meta">{{ bundleHint }}</span>
      <StoreTagList v-if="(row.tags?.length ?? 0) > 0" :tags="row.tags" class="row-tag-list" />
      <div v-if="version || releaseDate || moreVersions" class="library-mobile-details">
        <div class="version-stack">
          <div class="version-main">
            <span class="version-primary">{{ releaseDate || version || t.noValue }}</span>
            <span v-if="moreVersions" class="version-more">{{ moreVersions }}</span>
          </div>
          <div v-if="releaseDate && version" class="version-sub">{{ version }}</div>
        </div>
      </div>
    </AppCell>
    <td class="job-status">
      <div class="transfer-status">
        <div class="transfer-copy">
          <div class="transfer-line">
            <span class="badge" :class="{ warning: row.status === 'failed' }">{{ status }}</span>
            <span v-if="row.status === 'downloading' && row.speed > 0" class="transfer-speed">
              {{ bitrate(row.speed) }}
            </span>
            <span
              v-else-if="row.status === 'done' || (row.status !== 'downloading' && row.total > 0)"
              class="mobile-only transfer-size"
            >
              {{ size }}
            </span>
          </div>
          <small v-if="errorDetail">{{ errorDetail }}</small>
          <span v-if="row.status === 'downloading'" class="transfer-meta">
            {{ bytes(row.received) }}
            <template v-if="row.total > 0">/ {{ bytes(row.total) }}</template>
          </span>
          <div
            v-if="row.status === 'downloading' || row.status === 'preparing'"
            class="download-progress"
            :class="{ indeterminate: row.status === 'preparing' }"
            role="progressbar"
            :aria-label="row.name"
            :aria-valuenow="row.status === 'preparing' ? undefined : progress"
            :aria-valuemin="0"
            :aria-valuemax="100"
          >
            <span
              :key="row.status"
              :style="
                row.status === 'preparing'
                  ? undefined
                  : { transform: `scaleX(${(progress ?? 0) / 100})` }
              "
            />
          </div>
        </div>
        <button
          v-if="row.canManage && ['queued', 'downloading', 'preparing'].includes(row.status)"
          class="danger cancel-download"
          :disabled="busy"
          :aria-label="t.cancelDownload + ' — ' + row.name"
          :title="t.cancelDownload"
          :aria-busy="canceling"
          @click.stop="$emit('cancel')"
        >
          <span class="cancel-download-face">
            <span v-if="canceling" class="spinner"></span>
            <Icon v-else name="close" :size="16" />
          </span>
        </button>
        <button
          v-else-if="canRetry && row.status === 'failed'"
          type="button"
          class="icon-button retry-download"
          :disabled="busy"
          :aria-label="t.retryDownload + ' — ' + row.name"
          :title="t.retryDownload"
          :aria-busy="retrying"
          @click.stop="$emit('retry')"
        >
          <span v-if="retrying" class="spinner"></span>
          <Icon v-else name="refresh" :size="18" />
        </button>
      </div>
    </td>
    <td class="detail-cell version-cell">
      <div class="version-stack">
        <div class="version-main">
          <span class="version-primary">{{ releaseDate || version || t.noValue }}</span>
          <span v-if="moreVersions" class="version-more">{{ moreVersions }}</span>
        </div>
        <div v-if="releaseDate && version" class="version-sub">{{ version }}</div>
      </div>
    </td>
    <td class="detail-cell size-cell">{{ size }}</td>
    <td class="detail-cell date-cell">{{ date(row.createdAt) }}</td>
  </TableRow>
</template>

<style scoped>
.row-tag-list {
  margin-top: var(--s1);
}
.version-stack {
  display: grid;
  gap: 2px;
}
.version-main {
  display: flex;
  flex-wrap: wrap;
  align-items: baseline;
  column-gap: var(--s1);
  overflow-wrap: anywhere;
}
.version-primary {
  color: var(--text);
  font-weight: var(--medium);
  font-size: var(--xs);
  font-variant-numeric: tabular-nums;
}
.version-more {
  color: var(--muted);
  font-size: var(--xs);
  font-weight: var(--normal);
}
.version-sub {
  font-size: var(--xs);
  color: var(--muted);
}
.library-mobile-details {
  display: none;
}
.job-status small {
  display: block;
  margin-top: var(--s2);
}
@media (max-width: 600px) {
  .library-mobile-details {
    display: block;
    margin-top: var(--s1);
  }
  .version-stack {
    gap: 1px;
  }
  .job-status {
    grid-column: 2 / -1;
    margin-left: var(--s10);
  }
  .transfer-copy {
    flex: 1;
  }
}
.download-progress {
  display: block;
  height: var(--s1);
  width: 100%;
  overflow: hidden;
  background: var(--subtle-line);
  border-radius: var(--pill);
  margin-top: var(--s1);
}
.download-progress span {
  display: block;
  height: 100%;
  width: 100%;
  background: var(--accent);
  transform-origin: left;
  transform: scaleX(0);
  transition: transform var(--ease) linear;
}
.download-progress.indeterminate span {
  width: 35%;
  transform: translateX(-100%);
  transition: none;
  animation: shimmer 1.5s linear infinite;
}
.transfer-status {
  display: flex;
  align-items: center;
  gap: var(--s2);
}
.transfer-copy {
  flex: 0 1 auto;
  min-width: 0;
}
.transfer-copy:has(.download-progress) {
  flex: 1;
}
.transfer-line {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: var(--s1) var(--s2);
}
.transfer-speed,
.transfer-size,
.transfer-meta {
  color: var(--muted);
  font-size: var(--xs);
  font-variant-numeric: tabular-nums;
}
.transfer-meta {
  display: block;
  margin-top: var(--s1);
}
.cancel-download {
  width: var(--control);
  min-height: var(--control);
  height: var(--control);
  flex-shrink: 0;
  padding: 0;
  border: 0;
  border-radius: var(--r2);
  background: transparent;
}
.retry-download {
  height: var(--control);
}
.cancel-download:not(:disabled):hover,
.cancel-download:disabled {
  background: transparent;
}
.cancel-download-face {
  display: inline-flex;
  align-items: center;
  justify-content: center;
  width: 100%;
  height: 100%;
  flex-shrink: 0;
  border: 1px solid currentColor;
  border-radius: inherit;
  background: var(--soft);
}
.cancel-download:not(:disabled):hover .cancel-download-face {
  background: var(--selected);
}
</style>
