<script setup lang="ts">
import { onBeforeUnmount, useId, watch } from "vue";
import { useI18n } from "vue-i18n";

const props = withDefaults(defineProps<{ modelValue: boolean; title?: string; maxWidth?: string }>(), {
  title: "",
  maxWidth: "420px",
});
const emit = defineEmits<{ (e: "update:modelValue", value: boolean): void }>();
const { t } = useI18n();
const titleId = useId();

function close() {
  emit("update:modelValue", false);
}

function onKeydown(e: KeyboardEvent) {
  if (e.key === "Escape") close();
}

watch(
  () => props.modelValue,
  (open) => {
    if (open) {
      document.addEventListener("keydown", onKeydown);
    } else {
      document.removeEventListener("keydown", onKeydown);
    }
  },
  { immediate: true },
);

onBeforeUnmount(() => {
  document.removeEventListener("keydown", onKeydown);
});
</script>

<template>
  <Teleport to="body">
    <div v-if="modelValue" class="overlay" @click.self="close">
      <div class="dialog" role="dialog" aria-modal="true" :aria-labelledby="titleId" :style="{ maxWidth }">
        <div class="header">
          <h2 :id="titleId">{{ title }}</h2>
          <button class="icon-btn" type="button" :aria-label="t('common.close')" @click="close">✕</button>
        </div>
        <div class="body">
          <slot />
        </div>
      </div>
    </div>
  </Teleport>
</template>

<style scoped>
.overlay {
  position: fixed;
  inset: 0;
  background: rgba(12, 10, 9, 0.4);
  display: flex;
  align-items: center;
  justify-content: center;
  z-index: 100;
  padding: var(--space-base);
}
.dialog {
  width: 100%;
  max-height: calc(100vh - 2rem);
  overflow-y: auto;
  background: var(--surface);
  border-radius: var(--radius-xl);
  box-shadow: var(--shadow);
  border: 1px solid var(--hairline);
}
.header {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: var(--space-sm);
  padding: var(--space-md) var(--space-lg);
  border-bottom: 1px solid var(--hairline-soft);
}
.header h2 {
  margin: 0;
  font-family: var(--sans);
  font-size: 1.25rem;
  font-weight: 500;
  line-height: 1.35;
  letter-spacing: 0;
  color: var(--text-h);
}
.icon-btn {
  border: none;
  background: transparent;
  color: var(--muted);
  cursor: pointer;
  width: 32px;
  height: 32px;
  border-radius: var(--radius-pill);
  font-size: 0.9rem;
  display: inline-flex;
  align-items: center;
  justify-content: center;
}
.icon-btn:hover {
  background: var(--surface-hover);
  color: var(--text-h);
}
.body {
  padding: var(--space-lg);
}
</style>
