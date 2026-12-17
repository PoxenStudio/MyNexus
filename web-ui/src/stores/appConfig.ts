import { defineStore } from "pinia";
import { fetchConfig } from "../api/system";

export const useAppConfigStore = defineStore("appConfig", {
  state: () => ({
    chatEnabled: true,
    loaded: false,
  }),
  actions: {
    async load() {
      const cfg = await fetchConfig();
      this.chatEnabled = cfg.chat_enabled;
      this.loaded = true;
    },
    reset() {
      this.chatEnabled = true;
      this.loaded = false;
    },
  },
});
