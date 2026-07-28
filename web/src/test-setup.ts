import "@testing-library/jest-dom/vitest";
import { cleanup } from "@testing-library/react";
import { afterEach } from "vitest";

afterEach(cleanup);

// jsdom implements neither of these, and the session workspace uses both.
if (!globalThis.crypto?.randomUUID) {
  Object.defineProperty(globalThis, "crypto", {
    value: { ...globalThis.crypto, randomUUID: () => "00000000-0000-4000-8000-000000000000" },
    configurable: true,
  });
}

class MockEventSource {
  static instances: MockEventSource[] = [];
  listeners = new Map<string, Set<(event: Event) => void>>();
  closed = false;

  constructor(readonly url: string) {
    MockEventSource.instances.push(this);
  }

  addEventListener(type: string, handler: (event: Event) => void) {
    const set = this.listeners.get(type) ?? new Set();
    set.add(handler);
    this.listeners.set(type, set);
  }

  removeEventListener(type: string, handler: (event: Event) => void) {
    this.listeners.get(type)?.delete(handler);
  }

  close() {
    this.closed = true;
  }

  /** Deliver a named server-sent event to the component under test. */
  emit(type: string, data?: unknown) {
    const event =
      data === undefined
        ? new Event(type)
        : Object.assign(new Event(type), { data: JSON.stringify(data) });
    for (const handler of this.listeners.get(type) ?? []) handler(event);
  }
}

Object.defineProperty(globalThis, "EventSource", {
  value: MockEventSource,
  configurable: true,
  writable: true,
});

export { MockEventSource };
