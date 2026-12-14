// Copyright (C) 2026 Sascha Ittner <sascha.ittner@modusoft.de>
// SPDX-License-Identifier: GPL-2.0-or-later

// The generated watch client's subscribe settles with the server's answer:
// resolved by the acknowledgement naming it, rejected by a refusal naming it
// or by the socket closing first.
import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest';
import { installStubs, FakeWebSocket, flushMicrotasks } from './helpers';
import { HalcmdWatchClient } from '../src/generated/halcmd_watch_client';

beforeEach(() => {
  installStubs();
});

afterEach(() => {
  vi.unstubAllGlobals();
});

async function connected() {
  const c = new HalcmdWatchClient('ws://test');
  const p = c.connect();
  const ws = FakeWebSocket.instances[FakeWebSocket.instances.length - 1];
  ws.open();
  await p;
  return { c, ws };
}

const names = { api: 'halcmd', instance: 'halcmd', func: 'watch_items' };

describe('subscribe acknowledgement', () => {
  it('resolves only on the acknowledgement naming it', async () => {
    const { c, ws } = await connected();
    let done = false;
    const p = c.subscribe('watch_items', 50, () => {}).then(() => { done = true; });
    ws.message({ type: 'update', func: 'watch_items', data: {} });
    ws.message({ type: 'subscribed', ...names, func: 'other' });
    await flushMicrotasks();
    expect(done).toBe(false);
    ws.message({ type: 'subscribed', ...names });
    await p;
    expect(done).toBe(true);
  });

  it('rejects on a refusal naming it', async () => {
    const { c, ws } = await connected();
    const p = c.subscribe('watch_items', 50, () => {});
    ws.message({ type: 'error', message: 'unknown API: halcmd/halcmd', ...names });
    await expect(p).rejects.toThrow('unknown API');
  });

  it('rejects when the socket closes first', async () => {
    const { c, ws } = await connected();
    const p = c.subscribe('watch_items', 50, () => {});
    ws.serverClose();
    await expect(p).rejects.toThrow('closed');
  });

  it('rejects a subscribe on a socket already closed', async () => {
    const { c, ws } = await connected();
    ws.serverClose();
    await expect(c.subscribe('watch_items', 50, () => {})).rejects.toThrow('not connected');
  });

  it('rejects, not throws, a subscribe on a socket still connecting', async () => {
    const c = new HalcmdWatchClient('ws://test');
    void c.connect().catch(() => {});
    let p: Promise<void> | undefined;
    expect(() => { p = c.subscribe('watch_items', 50, () => {}); }).not.toThrow();
    await expect(p).rejects.toThrow('not connected');
  });

  it('answers subscribes to one watch in send order', async () => {
    const { c, ws } = await connected();
    const first = c.subscribe('watch_items', 50, () => {});
    const second = c.subscribe('watch_items', 50, () => {});
    ws.message({ type: 'error', message: 'refused', ...names });
    ws.message({ type: 'subscribed', ...names });
    await expect(first).rejects.toThrow('refused');
    await expect(second).resolves.toBeUndefined();
  });
});
