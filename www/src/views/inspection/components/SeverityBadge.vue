<template>
  <span class="severity-badge" :class="`severity-${normalized}`">
    <span class="dot"></span>
    {{ meta.label }}
  </span>
</template>

<script setup>
import { computed } from 'vue'
import { getSeverityMeta } from '../format'

defineOptions({ name: 'InspectionSeverityBadge' })

const props = defineProps({
  severity: {
    type: String,
    default: '',
  },
})

const normalized = computed(() => props.severity || 'unknown')
const meta = computed(() => getSeverityMeta(props.severity))
</script>

<style scoped>
.severity-badge {
  display: inline-flex;
  align-items: center;
  gap: 0.3rem;
  padding: 0.1rem 0.5rem;
  border-radius: 9999px;
  font-size: 0.75rem;
  font-weight: 500;
  white-space: nowrap;
}

.dot {
  width: 0.5rem;
  height: 0.5rem;
  border-radius: 9999px;
  flex-shrink: 0;
}

.severity-ok {
  background: #f0fdf4;
  color: #166534;
}

.severity-ok .dot {
  background: #16a34a;
}

.severity-warning {
  background: #fffbeb;
  color: #92400e;
}

.severity-warning .dot {
  background: #d97706;
}

.severity-critical {
  background: #fef2f2;
  color: #991b1b;
}

.severity-critical .dot {
  background: #dc2626;
}

.severity-info {
  background: #eff6ff;
  color: #1d4ed8;
}

.severity-info .dot {
  background: #3b82f6;
}

.severity-unknown {
  background: #f1f5f9;
  color: #475569;
}

.severity-unknown .dot {
  background: #64748b;
}

.severity-not_applicable {
  background: #f8fafc;
  color: #94a3b8;
}

.severity-not_applicable .dot {
  background: #cbd5e1;
}
</style>
