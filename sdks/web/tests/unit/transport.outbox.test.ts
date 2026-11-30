import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { enqueue, forget, MAX_OUTBOX, readOutbox, writeOutbox } from '@sdk/transport/outbox';
import { getInstallationId, resetIdentity } from '@sdk/transport/identity';
import type { WireRequest } from '@sdk/transport/wire';

function memoryStorage(limitBytes = Number.POSITIVE_INFINITY): Storage {
  const items = new Map<string, string>();
  return {
    get length() {
      return items.size;
    },
    clear: () => items.clear(),
    getItem: (key) => items.get(key) ?? null,
    key: (index) => [...items.keys()][index] ?? null,
    removeItem: (key) => void items.delete(key),
    setItem: (key, value) => {
      if (String(value).length > limitBytes) throw new DOMException('full', 'QuotaExceededError');
      items.set(key, String(value));
    },
  };
}

function request(n: number, screenshot = false): WireRequest {
  return {
    reportJson: JSON.stringify({ id: n }),
    screenshot: screenshot ? { mimeType: 'image/png', dataBase64: 'x'.repeat(1000) } : null,
  };
}

function useStorage(store: Storage): void {
  vi.stubGlobal('window', { localStorage: store });
}

beforeEach(() => resetIdentity());
afterEach(() => vi.unstubAllGlobals());

describe('outbox', () => {
  it('keeps reports in order and never twice', () => {
    useStorage(memoryStorage());
    enqueue(request(1));
    enqueue(request(2));
    enqueue(request(1));
    expect(readOutbox().map((r) => r.reportJson)).toEqual([request(2).reportJson, request(1).reportJson]);
  });

  it(`keeps at most ${MAX_OUTBOX} reports, dropping the oldest`, () => {
    useStorage(memoryStorage());
    for (let i = 0; i < MAX_OUTBOX + 3; i += 1) enqueue(request(i));
    const kept = readOutbox();
    expect(kept).toHaveLength(MAX_OUTBOX);
    expect(kept[0]!.reportJson).toBe(request(3).reportJson);
  });

  it('drops screenshots when storage is full', () => {
    useStorage(memoryStorage(500));
    enqueue(request(1, true));
    expect(readOutbox()).toEqual([request(1)]);
  });

  it('empties the storage key when nothing is left', () => {
    const store = memoryStorage();
    useStorage(store);
    enqueue(request(1));
    writeOutbox([]);
    expect(store.length).toBe(0);
  });

  it('ignores corrupt or foreign content', () => {
    const store = memoryStorage();
    useStorage(store);
    store.setItem('mseismo:outbox', '{not json');
    expect(readOutbox()).toEqual([]);
    store.setItem('mseismo:outbox', JSON.stringify({ not: 'a list' }));
    expect(readOutbox()).toEqual([]);
    store.setItem(
      'mseismo:outbox',
      JSON.stringify([request(1), { reportJson: 3 }, { reportJson: '{}', screenshot: { mimeType: 1 } }, null]),
    );
    expect(readOutbox()).toEqual([request(1)]);
  });

  it('forgets every kept copy of an accepted report, whatever the bytes', () => {
    useStorage(memoryStorage());
    enqueue({ reportJson: JSON.stringify({ id: 'ABC', retry: 1 }), screenshot: null });
    enqueue({ reportJson: JSON.stringify({ id: 'abc', retry: 2 }), screenshot: null });
    enqueue(request(7));
    forget({ reportJson: JSON.stringify({ id: 'abc' }), screenshot: null });
    expect(readOutbox()).toEqual([request(7)]);
    forget({ reportJson: 'not json', screenshot: null });
    expect(readOutbox()).toEqual([request(7)]);
  });

  it('does nothing without storage', () => {
    vi.stubGlobal('window', undefined);
    enqueue(request(1));
    expect(readOutbox()).toEqual([]);
  });
});

describe('installation ID', () => {
  it('is kept in storage and reused', () => {
    const store = memoryStorage();
    useStorage(store);
    const first = getInstallationId();
    resetIdentity();
    expect(getInstallationId()).toBe(first);
    expect(store.getItem('mseismo:installation_id')).toBe(first);
  });

  it('replaces a stored value that is not a UUID', () => {
    const store = memoryStorage();
    store.setItem('mseismo:installation_id', 'tampered');
    useStorage(store);
    expect(getInstallationId()).toMatch(/^[0-9a-f-]{36}$/);
  });

  it('still works when storage throws', () => {
    useStorage({
      ...memoryStorage(),
      getItem: () => {
        throw new Error('blocked');
      },
      setItem: () => {
        throw new Error('blocked');
      },
    } as Storage);
    expect(getInstallationId()).toMatch(/^[0-9a-f-]{36}$/);
  });
});
