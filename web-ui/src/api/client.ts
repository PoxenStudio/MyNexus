import axios from "axios";

export const apiClient = axios.create({
  baseURL: import.meta.env.VITE_API_BASE_URL || "/api/v1",
  timeout: 30_000,
  // Send the mnx_session cookie set by /auth/login even when the web-ui and
  // core-api are on different origins (production, non-proxied deployments).
  withCredentials: true,
});

let unauthorizedHandler: (() => void) | null = null;

/** 注册全局未认证回调，解耦 API 客户端与路由/状态仓库的循环依赖。 */
export function registerUnauthorizedHandler(handler: () => void) {
  unauthorizedHandler = handler;
}

apiClient.interceptors.response.use(
  (response) => response,
  (error: unknown) => {
    if (axios.isAxiosError(error) && error.response?.status === 401) {
      const url = error.config?.url || "";
      if (!url.endsWith("/auth/login") && !url.endsWith("/auth/me")) {
        unauthorizedHandler?.();
      }
    }
    return Promise.reject(error);
  },
);

/** 安全提取接口错误信息，避免在业务层使用 any 强转。 */
export function getApiError(err: unknown, fallback: string): string {
  if (typeof err === "object" && err !== null) {
    const record = err as { response?: { data?: { error?: unknown } }; message?: unknown };
    const apiMsg = record.response?.data?.error;
    if (typeof apiMsg === "string" && apiMsg.trim()) return apiMsg;
    if (typeof record.message === "string" && record.message.trim()) return record.message;
  }
  return fallback;
}
