import { describe, expect, it } from "vitest";
import { formatLocalIsoDate, isoDatesBetween, parseLocalIsoDate } from "../utils/dates";

describe("line chart local date helpers", () => {
  it("parses YYYY-MM-DD at local midnight rather than UTC", () => {
    const parsed = parseLocalIsoDate("2026-03-15");
    expect(parsed.getFullYear()).toBe(2026);
    expect(parsed.getMonth()).toBe(2);
    expect(parsed.getDate()).toBe(15);
    expect(parsed.getHours()).toBe(0);
    expect(formatLocalIsoDate(parsed)).toBe("2026-03-15");
  });

  it("builds inclusive local calendar ranges across month boundaries", () => {
    expect(isoDatesBetween("2026-01-30", "2026-02-02")).toEqual([
      "2026-01-30",
      "2026-01-31",
      "2026-02-01",
      "2026-02-02",
    ]);
  });
});
