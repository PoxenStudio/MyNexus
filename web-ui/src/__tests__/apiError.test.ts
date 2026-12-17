import { describe, expect, it } from "vitest";
import { getApiError } from "../api/client";

describe("getApiError", () => {
  it("prefers response.data.error over generic message", () => {
    const err = {
      response: { data: { error: "参数不合法" } },
      message: "Request failed with status code 400",
    };
    expect(getApiError(err, "默认错误")).toBe("参数不合法");
  });

  it("falls back to Error.message then caller fallback", () => {
    expect(getApiError(new Error("network down"), "默认错误")).toBe("network down");
    expect(getApiError({ response: { data: { error: "   " } } }, "默认错误")).toBe("默认错误");
    expect(getApiError(null, "默认错误")).toBe("默认错误");
  });
});
