<script setup lang="ts">
import { useI18n } from "vue-i18n";
import AppDialog from "./AppDialog.vue";

// Reusable replacement for the browser's native confirm()
withDefaults(
  defineProps<{
    modelValue: boolean;
    title: string;
    message: string;
    confirmText?: string;
    cancelText?: string;
    danger?: boolean;
  }>(),
  { confirmText: "", cancelText: "", danger: false },
);

const emit = defineEmits<{
  (e: "update:modelValue", value: boolean): void;
  (e: "confirm"): void;
  (e: "cancel"): void;
}>();

const { t } = useI18n();

function onCancel() {
  emit("update:modelValue", false);
  emit("cancel");
}

function onConfirm() {
  emit("update:modelValue", false);
  emit("confirm");
}
</script>

<template>
  <AppDialog :model-value="modelValue" :title="title" @update:model-value="onCancel">
    <p class="message">{{ message }}</p>
    <div class="dialog-actions">
      <button type="button" class="ghost" @click="onCancel">{{ cancelText || t("common.cancel") }}</button>
      <button type="button" :class="danger ? 'danger' : 'primary'" @click="onConfirm">
        {{ confirmText || t("common.confirm") }}
      </button>
    </div>
  </AppDialog>
</template>

<style scoped>
.message {
  margin: 0 0 var(--space-md);
  color: var(--text);
  line-height: 1.6;
  white-space: pre-wrap;
}
.dialog-actions {
  display: flex;
  justify-content: flex-end;
  gap: var(--space-xs);
}
button.ghost,
button.primary,
button.danger {
  padding: 9px 19px;
  border-radius: var(--radius-pill);
  cursor: pointer;
  font-size: 15px;
  font-weight: 500;
  line-height: 1.4;
}
button.ghost {
  border: 1px solid var(--hairline-strong);
  background: transparent;
  color: var(--ink);
}
button.ghost:hover {
  background: var(--surface-hover);
}
button.primary,
button.danger {
  border: none;
  color: var(--on-primary);
}
button.primary {
  background: var(--primary);
}
button.primary:hover {
  background: var(--primary-active);
}
button.danger {
  background: var(--error);
  color: #ffffff;
}
</style>
