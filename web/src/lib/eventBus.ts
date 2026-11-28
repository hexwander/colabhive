/**
 * Singleton `/ws/events` Event Bus (`web/src/lib/eventBus.ts`) (P2-7).
 * Guarantees that every browser tab / WebView2 pane opens AT MOST ONE WebSocket
 * regardless of how many pages (`App`, `WorkbenchPage`, `AgentRouterPage`, `TrayPopoverPage`)
 * subscribe to real-time telemetry events.
 */

import type { WSEvent } from '../types';
import { isDemoSiteMode, subscribeDemoWsEvents } from './demoSiteAdapter';

export interface WSConnectionState {
  connected: boolean;
  reconnecting: boolean;
  latencyMs: number | null;
  lastEventAt: number | null;
}

type EventListener = (event: WSEvent) => void;
type StateListener = (state: WSConnectionState) => void;

export interface WSTicketProvider {
  getStoredToken: () => string | null;
  createWsTicket: () => Promise<{ ticket?: string }>;
  onUnauthorized: () => void;
  isHttpStatus: (err: unknown, statuses: number[]) => boolean;
}

class SingletonWSEventBus {
  private eventListeners = new Set<EventListener>();
  private stateListeners = new Set<StateListener>();
  private state: WSConnectionState = {
    connected: false,
    reconnecting: false,
    latencyMs: null,
    lastEventAt: null,
  };

  private ws: WebSocket | null = null;
  private retryTimer: number | null = null;
  private demoUnsub: (() => void) | null = null;
  private attempt = 0;
  private connectSeq = 0;
  private active = false;
  private provider: WSTicketProvider | null = null;

  configure(provider: WSTicketProvider) {
    this.provider = provider;
  }

  getState(): WSConnectionState {
    return this.state;
  }

  private setState(updater: (prev: WSConnectionState) => WSConnectionState) {
    this.state = updater(this.state);
    for (const fn of this.stateListeners) {
      fn(this.state);
    }
  }

  subscribe(onEvent: EventListener | undefined, onState: StateListener): () => void {
    if (onEvent) this.eventListeners.add(onEvent);
    this.stateListeners.add(onState);
    onState(this.state);

    if (!this.active && this.stateListeners.size > 0) {
      this.start();
    }

    return () => {
      if (onEvent) this.eventListeners.delete(onEvent);
      this.stateListeners.delete(onState);
      if (this.stateListeners.size === 0 && this.eventListeners.size === 0) {
        this.stop();
      }
    };
  }

  reconnect() {
    if (!this.active) return;
    this.stop();
    if (this.stateListeners.size > 0 || this.eventListeners.size > 0) {
      this.start();
    }
  }

  private start() {
    if (this.active || typeof window === 'undefined') return;
    this.active = true;

    if (isDemoSiteMode()) {
      this.setState(() => ({
        connected: true,
        reconnecting: false,
        latencyMs: 12,
        lastEventAt: Date.now(),
      }));
      this.demoUnsub = subscribeDemoWsEvents((evt) => {
        const now = Date.now();
        this.setState((prev) => ({
          ...prev,
          connected: true,
          reconnecting: false,
          latencyMs: 10 + (now % 7),
          lastEventAt: now,
        }));
        for (const fn of this.eventListeners) {
          fn(evt);
        }
      });
      return;
    }

    this.attempt = 0;
    void this.connect();
  }

  private stop() {
    this.active = false;
    this.connectSeq += 1;
    if (this.retryTimer !== null && typeof window !== 'undefined') {
      window.clearTimeout(this.retryTimer);
      this.retryTimer = null;
    }
    if (this.demoUnsub) {
      this.demoUnsub();
      this.demoUnsub = null;
    }
    if (this.ws) {
      const sock = this.ws;
      this.ws = null;
      try {
        sock.onopen = null;
        sock.onmessage = null;
        sock.onclose = null;
        sock.onerror = null;
        sock.close();
      } catch {
        // ignore
      }
    }
    this.setState((prev) => ({
      ...prev,
      connected: false,
      reconnecting: false,
      latencyMs: null,
    }));
  }

  private scheduleReconnect() {
    if (!this.active || typeof window === 'undefined') return;
    if (this.retryTimer !== null) {
      window.clearTimeout(this.retryTimer);
    }
    const baseMs = Math.min(1000 * Math.pow(1.8, this.attempt), 15000);
    const jitter = Math.round(baseMs * (0.8 + Math.random() * 0.4));
    this.attempt += 1;
    this.retryTimer = window.setTimeout(() => {
      this.retryTimer = null;
      void this.connect();
    }, jitter);
  }

  private async connect() {
    if (!this.active || typeof window === 'undefined') return;
    const mySeq = ++this.connectSeq;
    const proto = window.location.protocol === 'https:' ? 'wss:' : 'ws:';
    const token = this.provider?.getStoredToken() ?? null;
    let query = '';

    if (token && this.provider) {
      try {
        const ticketRes = await this.provider.createWsTicket();
        if (!this.active || mySeq !== this.connectSeq) return;
        if (ticketRes?.ticket) {
          query = `?ticket=${encodeURIComponent(ticketRes.ticket)}`;
        } else {
          this.setState((prev) => ({ ...prev, connected: false, reconnecting: true }));
          this.scheduleReconnect();
          return;
        }
      } catch (err) {
        if (!this.active || mySeq !== this.connectSeq) return;
        if (this.provider.isHttpStatus(err, [401, 403])) {
          this.setState((prev) => ({ ...prev, connected: false, reconnecting: false }));
          this.provider.onUnauthorized();
          return;
        }
        if (this.provider.isHttpStatus(err, [404])) {
          query = `?token=${encodeURIComponent(token)}`;
        } else {
          this.setState((prev) => ({ ...prev, connected: false, reconnecting: true }));
          this.scheduleReconnect();
          return;
        }
      }
    }

    if (!this.active || mySeq !== this.connectSeq) return;
    const wsUrl = `${proto}//${window.location.host}/ws/events${query}`;
    const openedAt = performance.now();

    let socket: WebSocket;
    try {
      socket = new WebSocket(wsUrl);
      this.ws = socket;
    } catch {
      this.scheduleReconnect();
      return;
    }

    socket.onopen = () => {
      if (!this.active || mySeq !== this.connectSeq) return;
      this.attempt = 0;
      this.setState((prev) => ({
        ...prev,
        connected: true,
        reconnecting: false,
        latencyMs: Math.max(1, Math.round(performance.now() - openedAt)),
      }));
    };

    socket.onmessage = (msg) => {
      if (!this.active || mySeq !== this.connectSeq) return;
      try {
        const parsed = JSON.parse(String(msg.data)) as WSEvent;
        const now = Date.now();
        const serverTs = parsed.timestamp ? Date.parse(parsed.timestamp) : NaN;
        const rtt = !Number.isNaN(serverTs)
          ? Math.max(1, Math.min(999, Math.abs(now - serverTs)))
          : null;
        this.setState((prev) => ({
          ...prev,
          lastEventAt: now,
          latencyMs: rtt ?? prev.latencyMs,
        }));
        for (const fn of this.eventListeners) {
          fn(parsed);
        }
      } catch {
        // Ignore malformed non-JSON frames
      }
    };

    socket.onclose = () => {
      if (!this.active || mySeq !== this.connectSeq) return;
      this.setState((prev) => ({ ...prev, connected: false, reconnecting: true }));
      this.scheduleReconnect();
    };

    socket.onerror = () => {
      socket.close();
    };
  }
}

export const wsEventBus = new SingletonWSEventBus();
