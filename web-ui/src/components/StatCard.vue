<script setup lang="ts">
defineProps<{ label: string; value: number | string }>();
</script>

<template>
  <div class="stat-card">
    <div class="value">{{ value }}</div>
    <div class="label">{{ label }}</div>
  </div>
</template>

<style scoped>
.stat-card {
  background: var(--surface);
  border: 1px solid var(--hairline);
  border-radius: var(--radius-xl);
  padding: var(--space-lg);
  min-width: 140px;
}
.value {
  font-family: var(--display);
  font-size: 2rem;
  font-weight: 300;
  line-height: 1.13;
  letter-spacing: -0.32px;
  color: var(--text-h);
}
.label {
  font-size: 14px;
  color: var(--muted);
  margin-top: var(--space-xxs);
}
</style>
