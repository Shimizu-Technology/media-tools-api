import { act } from 'react';
import { createRoot, type Root } from 'react-dom/client';

type Listener = (event: FakeEvent) => void;

export class FakeEvent {
  type: string;
  bubbles: boolean;
  cancelable: boolean;
  defaultPrevented = false;
  target: FakeNode | null = null;
  currentTarget: FakeNode | null = null;

  constructor(type: string, init?: { bubbles?: boolean; cancelable?: boolean }) {
    this.type = type;
    this.bubbles = Boolean(init?.bubbles);
    this.cancelable = Boolean(init?.cancelable);
  }

  preventDefault() {
    this.defaultPrevented = true;
  }

  stopPropagation() {}
  stopImmediatePropagation() {}
}

export class FakeNode {
  nodeType: number;
  nodeName: string;
  ownerDocument: FakeDocument;
  parentNode: FakeNode | null = null;
  childNodes: FakeNode[] = [];
  private listeners = new Map<string, Set<Listener>>();

  constructor(nodeType: number, nodeName: string, ownerDocument: FakeDocument) {
    this.nodeType = nodeType;
    this.nodeName = nodeName;
    this.ownerDocument = ownerDocument;
  }

  get firstChild(): FakeNode | null {
    return this.childNodes[0] ?? null;
  }

  get lastChild(): FakeNode | null {
    return this.childNodes[this.childNodes.length - 1] ?? null;
  }

  get nextSibling(): FakeNode | null {
    if (!this.parentNode) return null;
    const idx = this.parentNode.childNodes.indexOf(this);
    return idx >= 0 ? (this.parentNode.childNodes[idx + 1] ?? null) : null;
  }

  get previousSibling(): FakeNode | null {
    if (!this.parentNode) return null;
    const idx = this.parentNode.childNodes.indexOf(this);
    return idx > 0 ? this.parentNode.childNodes[idx - 1] : null;
  }

  appendChild<T extends FakeNode>(child: T): T {
    if (child.parentNode) child.parentNode.removeChild(child);
    child.parentNode = this;
    this.childNodes.push(child);
    return child;
  }

  insertBefore<T extends FakeNode>(child: T, reference: FakeNode | null): T {
    if (!reference) return this.appendChild(child);
    if (child.parentNode) child.parentNode.removeChild(child);
    const idx = this.childNodes.indexOf(reference);
    if (idx === -1) return this.appendChild(child);
    child.parentNode = this;
    this.childNodes.splice(idx, 0, child);
    return child;
  }

  removeChild<T extends FakeNode>(child: T): T {
    const idx = this.childNodes.indexOf(child);
    if (idx >= 0) {
      this.childNodes.splice(idx, 1);
      child.parentNode = null;
    }
    return child;
  }

  addEventListener(type: string, listener: Listener) {
    let set = this.listeners.get(type);
    if (!set) {
      set = new Set();
      this.listeners.set(type, set);
    }
    set.add(listener);
  }

  removeEventListener(type: string, listener: Listener) {
    this.listeners.get(type)?.delete(listener);
  }

  dispatchEvent(event: FakeEvent): boolean {
    event.target = this;
    const path: FakeNode[] = [this];
    let cursor = this.parentNode;
    while (cursor) {
      path.push(cursor);
      cursor = cursor.parentNode;
    }
    for (let i = 0; i < path.length; i += 1) {
      const node = path[i];
      if (i > 0 && !event.bubbles) break;
      event.currentTarget = node;
      const set = node.listeners.get(event.type);
      if (set) {
        for (const fn of [...set]) {
          fn(event);
        }
      }
    }
    return !event.defaultPrevented;
  }

  get textContent(): string {
    return this.childNodes.map((child) => child.textContent).join('');
  }

  set textContent(value: string) {
    for (const child of this.childNodes) child.parentNode = null;
    this.childNodes = [];
    if (value) {
      this.appendChild(this.ownerDocument.createTextNode(value));
    }
  }
}

export class FakeText extends FakeNode {
  data: string;

  constructor(data: string, ownerDocument: FakeDocument) {
    super(3, '#text', ownerDocument);
    this.data = data;
  }

  get nodeValue(): string {
    return this.data;
  }

  set nodeValue(value: string) {
    this.data = String(value);
  }

  override get textContent(): string {
    return this.data;
  }

  override set textContent(value: string) {
    this.data = String(value);
  }
}

export class FakeElement extends FakeNode {
  tagName: string;
  attributes = new Map<string, string>();
  style: Record<string, unknown> = {
    setProperty(name: string, value: string) {
      this[name] = value;
    },
    removeProperty(name: string) {
      delete this[name];
    },
  };
  value = '';
  checked = false;
  disabled = false;
  hidden = false;
  tabIndex = -1;
  namespaceURI = 'http://www.w3.org/1999/xhtml';

  // Media element properties (used by <audio>)
  currentTime = 0;
  duration = Number.NaN;
  readyState = 0;
  networkState = 0;
  paused = true;
  playbackRate = 1;
  loadCalls = 0;
  playCalls = 0;
  pauseCalls = 0;
  playImpl: () => Promise<void> = () => {
    this.paused = false;
    return Promise.resolve();
  };

  constructor(tagName: string, ownerDocument: FakeDocument) {
    const upper = tagName.toUpperCase();
    super(1, upper, ownerDocument);
    this.tagName = upper;
  }

  get id(): string {
    return this.attributes.get('id') ?? '';
  }

  set id(val: string) {
    this.setAttribute('id', val);
  }

  get className(): string {
    return this.attributes.get('class') ?? '';
  }

  set className(val: string) {
    this.setAttribute('class', val);
  }

  get src(): string {
    return this.attributes.get('src') ?? '';
  }

  set src(val: string) {
    this.setAttribute('src', val);
  }

  setAttribute(name: string, value: string) {
    this.attributes.set(name, String(value));
  }

  getAttribute(name: string): string | null {
    return this.attributes.get(name) ?? null;
  }

  removeAttribute(name: string) {
    this.attributes.delete(name);
  }

  hasAttribute(name: string): boolean {
    return this.attributes.has(name);
  }

  load() {
    this.loadCalls += 1;
  }

  play(): Promise<void> {
    this.playCalls += 1;
    return this.playImpl();
  }

  pause() {
    this.pauseCalls += 1;
    this.paused = true;
  }

  scrollIntoView() {}
  focus() {}
  blur() {}
  setPointerCapture() {}
  getBoundingClientRect() {
    return { left: 0, top: 0, width: 320, height: 68, right: 320, bottom: 68 };
  }

  querySelector(selector: string): FakeElement | null {
    const results = this.querySelectorAll(selector);
    return results[0] ?? null;
  }

  querySelectorAll(selector: string): FakeElement[] {
    const matches: FakeElement[] = [];
    const visit = (node: FakeNode) => {
      for (const child of node.childNodes) {
        if (child instanceof FakeElement) {
          if (matchesSelector(child, selector)) matches.push(child);
          visit(child);
        }
      }
    };
    visit(this);
    return matches;
  }
}

function matchesSelector(el: FakeElement, selector: string): boolean {
  if (selector.startsWith('#')) {
    return el.id === selector.slice(1);
  }
  const attrMatch = /^\[([^=\]]+)(?:="([^"]*)")?\]$/.exec(selector);
  if (attrMatch) {
    const [, attr, expected] = attrMatch;
    if (!el.hasAttribute(attr)) return false;
    return expected === undefined || el.getAttribute(attr) === expected;
  }
  return el.tagName.toLowerCase() === selector.toLowerCase();
}

export class FakeDocument extends FakeNode {
  documentElement: FakeElement;
  body: FakeElement;
  head: FakeElement;
  activeElement: FakeElement | null = null;
  visibilityState: 'visible' | 'hidden' = 'visible';
  defaultView: unknown = null;

  constructor() {
    super(9, '#document', null as unknown as FakeDocument);
    this.ownerDocument = this;
    this.documentElement = new FakeElement('html', this);
    this.head = new FakeElement('head', this);
    this.body = new FakeElement('body', this);
    this.documentElement.appendChild(this.head);
    this.documentElement.appendChild(this.body);
    this.appendChild(this.documentElement);
  }

  createElement(tag: string): FakeElement {
    return new FakeElement(tag, this);
  }

  createElementNS(_ns: string, tag: string): FakeElement {
    return new FakeElement(tag, this);
  }

  createTextNode(text: string): FakeText {
    return new FakeText(String(text), this);
  }

  getElementById(id: string): FakeElement | null {
    return this.documentElement.querySelector(`#${id}`);
  }

  querySelector(selector: string): FakeElement | null {
    return this.documentElement.querySelector(selector);
  }

  querySelectorAll(selector: string): FakeElement[] {
    return this.documentElement.querySelectorAll(selector);
  }
}

export interface TestDomHandle {
  document: FakeDocument;
  container: FakeElement;
  root: Root;
  render: (element: React.ReactNode) => Promise<void>;
  unmount: () => Promise<void>;
  cleanup: () => Promise<void>;
}

/**
 * Installs a lightweight DOM globals shim for React 19 `createRoot` + `act`
 * tests in Vitest's Node environment without adding external packages.
 */
export function createTestDom(): TestDomHandle {
  const prevGlobals = {
    window: globalThis.window,
    document: globalThis.document,
    Node: globalThis.Node,
    HTMLElement: globalThis.HTMLElement,
    HTMLIFrameElement: globalThis.HTMLIFrameElement,
    SVGElement: globalThis.SVGElement,
    Element: globalThis.Element,
    Event: globalThis.Event,
    IS_REACT_ACT_ENVIRONMENT: (globalThis as Record<string, unknown>).IS_REACT_ACT_ENVIRONMENT,
  };

  const doc = new FakeDocument();
  const win: Record<string, unknown> = {
    document: doc,
    history: { state: { idx: 0 } },
    location: { href: 'http://localhost/', pathname: '/', search: '', hash: '' },
    navigator: { userAgent: 'vitest' },
    setTimeout: globalThis.setTimeout.bind(globalThis),
    clearTimeout: globalThis.clearTimeout.bind(globalThis),
    addEventListener: () => {},
    removeEventListener: () => {},
    dispatchEvent: () => true,
    open: () => null,
    confirm: () => true,
    Node: FakeNode,
    Element: FakeElement,
    HTMLElement: FakeElement,
    HTMLIFrameElement: class FakeIFrameElement extends FakeElement {},
    SVGElement: class FakeSVGElement extends FakeElement {},
    Event: FakeEvent,
  };
  doc.defaultView = win;

  (globalThis as Record<string, unknown>).window = win;
  (globalThis as Record<string, unknown>).document = doc;
  (globalThis as Record<string, unknown>).Node = FakeNode;
  (globalThis as Record<string, unknown>).Element = FakeElement;
  (globalThis as Record<string, unknown>).HTMLElement = FakeElement;
  (globalThis as Record<string, unknown>).HTMLIFrameElement = win.HTMLIFrameElement;
  (globalThis as Record<string, unknown>).SVGElement = win.SVGElement;
  (globalThis as Record<string, unknown>).Event = FakeEvent;
  (globalThis as Record<string, unknown>).IS_REACT_ACT_ENVIRONMENT = true;

  const container = doc.createElement('div');
  doc.body.appendChild(container);
  const root = createRoot(container as unknown as Element);

  let unmounted = false;
  const render = async (element: React.ReactNode) => {
    await act(async () => {
      root.render(element);
    });
  };
  const unmount = async () => {
    if (unmounted) return;
    unmounted = true;
    await act(async () => {
      root.unmount();
    });
  };
  const cleanup = async () => {
    await unmount();
    (globalThis as Record<string, unknown>).window = prevGlobals.window;
    (globalThis as Record<string, unknown>).document = prevGlobals.document;
    (globalThis as Record<string, unknown>).Node = prevGlobals.Node;
    (globalThis as Record<string, unknown>).HTMLElement = prevGlobals.HTMLElement;
    (globalThis as Record<string, unknown>).HTMLIFrameElement = prevGlobals.HTMLIFrameElement;
    (globalThis as Record<string, unknown>).SVGElement = prevGlobals.SVGElement;
    (globalThis as Record<string, unknown>).Element = prevGlobals.Element;
    (globalThis as Record<string, unknown>).Event = prevGlobals.Event;
    (globalThis as Record<string, unknown>).IS_REACT_ACT_ENVIRONMENT = prevGlobals.IS_REACT_ACT_ENVIRONMENT;
  };

  return { document: doc, container, root, render, unmount, cleanup };
}

export async function flushPromises(): Promise<void> {
  await act(async () => {
    await Promise.resolve();
    await Promise.resolve();
    await Promise.resolve();
  });
}
