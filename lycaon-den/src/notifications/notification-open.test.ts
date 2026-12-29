import { afterEach, describe, expect, it, vi } from "vitest";
import {
  openSessionFromNotification,
  registerNotificationSessionOpenSink,
} from "./notification-open.ts";

describe("notification session open handoff", () => {
  afterEach(() => {
    // Drain any buffered session and clear any registered sink between tests.
    const dispose = registerNotificationSessionOpenSink(() => {});
    dispose();
  });

  it("buffers only the last nonblank trimmed session before registration and drains it once", () => {
    openSessionFromNotification("  sess-a  ");
    openSessionFromNotification("");
    openSessionFromNotification("   ");
    openSessionFromNotification(undefined);
    openSessionFromNotification("  sess-b  ");
    openSessionFromNotification("   ");

    const firstSink = vi.fn();
    const disposeFirst = registerNotificationSessionOpenSink(firstSink);
    expect(firstSink).toHaveBeenCalledTimes(1);
    expect(firstSink).toHaveBeenCalledWith("sess-b");

    disposeFirst();
    const secondSink = vi.fn();
    const disposeSecond = registerNotificationSessionOpenSink(secondSink);
    expect(secondSink).not.toHaveBeenCalled();
    disposeSecond();
  });

  it("delivers trimmed nonblank sessions directly to the active sink and ignores blanks", () => {
    const sink = vi.fn();
    const dispose = registerNotificationSessionOpenSink(sink);

    openSessionFromNotification("  sess-live  ");
    openSessionFromNotification("");
    openSessionFromNotification("   ");
    openSessionFromNotification(undefined);

    expect(sink).toHaveBeenCalledTimes(1);
    expect(sink).toHaveBeenCalledWith("sess-live");
    dispose();
  });

  it("protects a replacement sink from stale disposal and drains again after active disposal", () => {
    const firstSink = vi.fn();
    const secondSink = vi.fn();
    const thirdSink = vi.fn();
    const fourthSink = vi.fn();

    const disposeFirst = registerNotificationSessionOpenSink(firstSink);
    const disposeSecond = registerNotificationSessionOpenSink(secondSink);

    // Stale disposal of the replaced sink must not clear the current sink.
    disposeFirst();
    openSessionFromNotification("sess-c");
    expect(firstSink).not.toHaveBeenCalled();
    expect(secondSink).toHaveBeenCalledTimes(1);
    expect(secondSink).toHaveBeenCalledWith("sess-c");

    // Disposing the active sink returns to buffering until the next registration.
    disposeSecond();
    openSessionFromNotification("sess-d");
    expect(secondSink).toHaveBeenCalledTimes(1);

    const disposeThird = registerNotificationSessionOpenSink(thirdSink);
    expect(thirdSink).toHaveBeenCalledTimes(1);
    expect(thirdSink).toHaveBeenCalledWith("sess-d");

    // Subsequent registration must not replay the already-drained session.
    const disposeFourth = registerNotificationSessionOpenSink(fourthSink);
    expect(fourthSink).not.toHaveBeenCalled();

    disposeThird();
    disposeFourth();
  });
});
