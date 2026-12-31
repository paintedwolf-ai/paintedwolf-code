/**
 * Shared operation guards (`OperationScope`, `LatestOperation`, and keyed variants).
 *
 * Who ends an operation is decided by where its result goes, not by who started it:
 * if the result goes into a store that lives longer than the component, leaving the component does not end it.
 * Because `onFinally` does not run for a dead token, any busy flag must be reset by whoever ends the token.
 */

/** Explicit target binding checked alongside token liveness. */
export interface OperationTarget<TTarget> {
  /** Reads the live target that operations are expected to match. */
  current(): TTarget;
  /** Explicit logical equality comparator; never relies on object identity. */
  equals(captured: TTarget, live: TTarget): boolean;
}

/** Handle for one captured or started operation. */
export interface OperationToken {
  /** True while not invalidated and matching its captured target; throws after `finish()`. */
  isCurrent(): boolean;
  /** Marks this operation done, optionally runs `onCurrent` if still current, and returns whether it was current. */
  finish(onCurrent?: () => void): boolean;
}

/**
 * Callbacks for guarded read operations.
 *
 * Only use `runRead` for reads where a late failure can safely be ignored.
 * Writes must capture/begin a token directly and decide explicitly how to
 * handle a late failure.
 */
export interface OperationReadHandlers<T> {
  onSuccess?: (value: T) => void;
  onError?: (error: unknown) => void;
  onFinally?: () => void;
}

async function runReadWithToken<T>(
  token: OperationToken,
  work: () => Promise<T>,
  handlers: OperationReadHandlers<T>,
): Promise<T | undefined> {
  try {
    const value = await work();
    if (!token.isCurrent()) return undefined;
    handlers.onSuccess?.(value);
    return value;
  } catch (error) {
    if (token.isCurrent()) handlers.onError?.(error);
    return undefined;
  } finally {
    token.finish(() => handlers.onFinally?.());
  }
}

/**
 * Tracks any number of concurrent operations that share one invalidation boundary.
 *
 * Calling `capture()` returns a live token without ending sibling tokens.
 * Calling `invalidate()` ends every previously captured token at once.
 */
export class OperationScope<TTarget = void> {
  readonly #target?: OperationTarget<TTarget>;
  readonly #onIdle?: () => void;
  #epoch = 0;
  #alive = 0;

  constructor(target?: OperationTarget<TTarget>, onIdle?: () => void) {
    this.#target = target;
    this.#onIdle = onIdle;
  }

  capture(): OperationToken {
    const epoch = this.#epoch;
    const hasTarget = this.#target !== undefined;
    const capturedTarget = hasTarget ? this.#target!.current() : (undefined as TTarget);
    let finished = false;
    this.#alive += 1;

    const targetMatches = (): boolean =>
      !hasTarget || this.#target!.equals(capturedTarget, this.#target!.current());

    const isEpochLive = (): boolean => !finished && this.#epoch === epoch;

    return {
      isCurrent: () => {
        if (finished) {
          throw new Error("OperationToken.isCurrent() cannot be called after finish(); use the return value or callback of finish().");
        }
        return isEpochLive() && targetMatches();
      },
      finish: (onCurrent?: () => void) => {
        if (!isEpochLive()) {
          finished = true;
          return false;
        }
        const stillCurrent = targetMatches();
        finished = true;
        this.#alive -= 1;
        if (this.#alive === 0) this.#onIdle?.();
        if (stillCurrent) onCurrent?.();
        return stillCurrent;
      },
    };
  }

  invalidate(): void {
    this.#epoch += 1;
    const hadAlive = this.#alive > 0;
    this.#alive = 0;
    if (hadAlive) this.#onIdle?.();
  }

  /** Atomically invalidates prior tokens and captures a fresh one without firing `onIdle`. */
  replace(): OperationToken {
    this.#epoch += 1;
    this.#alive = 0;
    return this.capture();
  }

  inFlight(): boolean {
    return this.#alive > 0;
  }

  runRead<T>(
    work: () => Promise<T>,
    handlers: OperationReadHandlers<T>,
  ): Promise<T | undefined> {
    return runReadWithToken(this.capture(), work, handlers);
  }
}

/**
 * Tracks a single latest operation where each new start supersedes earlier ones.
 *
 * Built directly on `OperationScope`: `begin()` invalidates the prior epoch
 * and captures a fresh token.
 */
export class LatestOperation<TTarget = void> {
  readonly #scope: OperationScope<TTarget>;

  constructor(target?: OperationTarget<TTarget>, onIdle?: () => void) {
    this.#scope = new OperationScope(target, onIdle);
  }

  begin(): OperationToken {
    return this.#scope.replace();
  }

  invalidate(): void {
    this.#scope.invalidate();
  }

  inFlight(): boolean {
    return this.#scope.inFlight();
  }

  runRead<T>(
    work: () => Promise<T>,
    handlers: OperationReadHandlers<T>,
  ): Promise<T | undefined> {
    return runReadWithToken(this.begin(), work, handlers);
  }
}

/**
 * Per-key `OperationScope`.
 *
 * Entries remain in the map while any token for that key is alive and are
 * removed once no live token remains.
 */
export class KeyedOperationScope<TKey, TTarget = void> {
  readonly #scopes = new Map<TKey, OperationScope<TTarget>>();
  readonly #targetForKey?: (key: TKey) => OperationTarget<TTarget>;

  constructor(targetForKey?: (key: TKey) => OperationTarget<TTarget>) {
    this.#targetForKey = targetForKey;
  }

  capture(key: TKey): OperationToken {
    let scope = this.#scopes.get(key);
    if (!scope) {
      const created = new OperationScope(this.#targetForKey?.(key), () => {
        if (this.#scopes.get(key) === created && !created.inFlight()) {
          this.#scopes.delete(key);
        }
      });
      this.#scopes.set(key, created);
      scope = created;
    }
    return scope.capture();
  }

  invalidate(key: TKey): void {
    const scope = this.#scopes.get(key);
    if (!scope) return;
    scope.invalidate();
    if (this.#scopes.get(key) === scope && !scope.inFlight()) {
      this.#scopes.delete(key);
    }
  }

  invalidateAll(): void {
    const entries = [...this.#scopes.values()];
    this.#scopes.clear();
    for (const scope of entries) scope.invalidate();
  }

  inFlight(key: TKey): boolean {
    return this.#scopes.get(key)?.inFlight() ?? false;
  }

  get size(): number {
    return this.#scopes.size;
  }

  runRead<T>(
    key: TKey,
    work: () => Promise<T>,
    handlers: OperationReadHandlers<T>,
  ): Promise<T | undefined> {
    return runReadWithToken(this.capture(key), work, handlers);
  }
}

/**
 * Per-key `LatestOperation`.
 *
 * Entries remain in the map while an operation for that key is alive and are
 * removed once it finishes or is invalidated.
 */
export class KeyedLatestOperation<TKey, TTarget = void> {
  readonly #operations = new Map<TKey, LatestOperation<TTarget>>();
  readonly #targetForKey?: (key: TKey) => OperationTarget<TTarget>;

  constructor(targetForKey?: (key: TKey) => OperationTarget<TTarget>) {
    this.#targetForKey = targetForKey;
  }

  begin(key: TKey): OperationToken {
    let op = this.#operations.get(key);
    if (!op) {
      const created = new LatestOperation(this.#targetForKey?.(key), () => {
        if (this.#operations.get(key) === created && !created.inFlight()) {
          this.#operations.delete(key);
        }
      });
      this.#operations.set(key, created);
      op = created;
    }
    return op.begin();
  }

  invalidate(key: TKey): void {
    const op = this.#operations.get(key);
    if (!op) return;
    op.invalidate();
    if (this.#operations.get(key) === op && !op.inFlight()) {
      this.#operations.delete(key);
    }
  }

  invalidateAll(): void {
    const entries = [...this.#operations.values()];
    this.#operations.clear();
    for (const op of entries) op.invalidate();
  }

  inFlight(key: TKey): boolean {
    return this.#operations.get(key)?.inFlight() ?? false;
  }

  get size(): number {
    return this.#operations.size;
  }

  runRead<T>(
    key: TKey,
    work: () => Promise<T>,
    handlers: OperationReadHandlers<T>,
  ): Promise<T | undefined> {
    return runReadWithToken(this.begin(key), work, handlers);
  }
}
