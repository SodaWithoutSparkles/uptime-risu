import { useEffect, useRef, useState } from 'react';
import { errorMessage, getSnapshot, readEvents } from './api.js';

function applyFrames(snapshot, frames) {
  if (!snapshot || !frames.length) return snapshot;
  const monitors = new Map();
  const groups = new Map();
  for (const [event, data] of frames) {
    if (event === 'result') {
      if (!monitors.has(data.monitor_id)) monitors.set(data.monitor_id, []);
      monitors.get(data.monitor_id).push([event, data]);
    } else {
      const changes = data.resource_kind === 'group' ? groups : monitors;
      if (!changes.has(data.resource_id)) changes.set(data.resource_id, []);
      changes.get(data.resource_id).push([event, data]);
    }
  }
  const generated = Date.parse(snapshot.generated_at);
  function patch(resource, changes) {
    let next = resource;
    for (const [event, data] of changes || []) {
      if (event === 'transition' && Date.parse(data.at) >= generated) next = { ...next, state: data.to_state };
      if (event === 'result' && Object.hasOwn(resource, 'latency_ms') &&
          (!next.last_check_at || Date.parse(data.at) >= Date.parse(next.last_check_at))) {
        next = { ...next, last_check_at: data.at, next_check_at: data.next_check_at || null,
          latency_ms: data.latency_ms, result_class: data.result_class, error: data.error };
      }
    }
    return next;
  }
  return {
    ...snapshot,
    monitors: monitors.size ? snapshot.monitors.map(row => patch(row, monitors.get(row.id))) : snapshot.monitors,
    groups: groups.size ? snapshot.groups.map(row => patch(row, groups.get(row.id))) : snapshot.groups,
  };
}

export function useProbe(connection) {
  const [live, setLive] = useState(null);
  const [revision, setRevision] = useState(0);
  const refresh = useRef(() => {});
  useEffect(() => {
    if (connection.token === null) return;
    const controller = new AbortController();
    const { signal } = controller;
    let snapshot = connection.snapshot || null;
    let phase = 'connecting';
    let cursor;
    let queued = [];
    let pending = false;
    let flushTimer;
    let reconcileTimer;
    let retryTimer;
    let backoff = 1_000;
    let lastSync = snapshot ? Date.now() : null;
    let issue = '';

    function publish() {
      if (!signal.aborted) setLive({ connection, snapshot, phase, lastSync, issue });
    }

    function fail(error) {
      if (signal.aborted) return;
      issue = errorMessage(error);
      if (error?.status === 401 || error?.status === 403) {
        snapshot = null;
        phase = 'denied';
        publish();
        controller.abort();
      } else {
        phase = 'stale';
        publish();
      }
    }

    function flush() {
      if (signal.aborted || pending || !queued.length) return;
      snapshot = applyFrames(snapshot, queued);
      queued = [];
      if (phase === 'live') lastSync = Date.now();
      publish();
    }

    async function reconcile() {
      if (signal.aborted || pending) return;
      pending = true;
      try {
        snapshot = await getSnapshot(connection, { signal });
        if (signal.aborted) return;
        lastSync = Date.now();
        if (phase !== 'live') phase = 'polling';
        issue = '';
        setRevision(value => value + 1);
      } catch (error) {
        fail(error);
      } finally {
        pending = false;
      }
      flush();
      publish();
    }

    async function subscribe() {
      if (signal.aborted) return;
      try {
        await readEvents(connection, {
          cursor, signal,
          onOpen() {
            phase = 'live';
            issue = '';
            backoff = 1_000;
            publish();
            reconcile();
          },
          onEvent(event, data, id) {
            if (event === 'transition' && id) {
              if (id === cursor) return;
              cursor = id;
            }
            if (event === 'resync') cursor = undefined;
            if (event === 'transition' || event === 'resync') {
              clearTimeout(reconcileTimer);
              reconcileTimer = setTimeout(reconcile, 650);
            }
            if (event === 'transition' || event === 'result') {
              queued.push([event, data]);
              if (queued.length === 1) flushTimer = setTimeout(flush, 200);
            }
          },
        });
        if (!signal.aborted) fail(new Error('The live event stream disconnected.'));
      } catch (error) {
        fail(error);
      }
      if (signal.aborted) return;
      if (!snapshot) reconcile();
      retryTimer = setTimeout(subscribe, backoff);
      backoff = Math.min(backoff * 2, 30_000);
    }

    refresh.current = reconcile;
    publish();
    if (!snapshot) reconcile();
    subscribe();
    const timer = setInterval(reconcile, 60_000);
    return () => {
      controller.abort();
      clearInterval(timer);
      clearTimeout(flushTimer);
      clearTimeout(reconcileTimer);
      clearTimeout(retryTimer);
      refresh.current = () => {};
    };
  }, [connection]);

  const current = live?.connection === connection ? live : null;
  return { snapshot: current?.snapshot || null, phase: current?.phase || 'connecting',
    lastSync: current?.lastSync, issue: current?.issue, revision, refresh: () => refresh.current() };
}
