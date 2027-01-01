const VIRTUAL_MAX_SCROLL_HEIGHT = 4000000;
const DIALOG_SCROLL_CONTAINER_SELECTOR = "textarea, .form-dialog, .settings-body, .print-settings, .convert-body, .convert-head, .convert-messages, .object-picker-list, .create-image-list, .resource-heading, .resource-list-body, .resource-viewer, .document-list, .panel-tabs, .info-rows, .appearance-navigation, .appearance-content, .splice-options, .splice-grid-scroll, .splice-stitch-layout, .splice-stitch-list, .splice-table-wrap, .invoice-table-scroll, .form-status, .gradient-stop-head, #gradientStops, [data-scroll-container]";

function isDialogScrollContainer(node, panel) {
	if (node === panel) return true;
	const tag = node.tagName;
	if (tag === "TEXTAREA") return true;
	if (node.matches?.(DIALOG_SCROLL_CONTAINER_SELECTOR)) return true;
	const ov = node.style?.overflow || node.style?.overflowY || node.style?.overflowX || "";
	return ov === "auto" || ov === "scroll";
}

export class VirtualList {
	constructor(container, render) {
		this.container = container;
		this.render = render;
		this.rows = new Map();
		this.rowHeight = 100;
		this.offsetBuf = new Float64Array(64);
		this.offsets = this.offsetBuf.subarray(0, 1);
		this.lastVOff = 0;
		this.viewportWidth = 0;
		this.viewportHeight = 0;
		this.pendingHeights = new Map();
		this._orderedIndices = [];
		this.viewportChanged = false;
		this.scrollFrame = 0;
		this.frame = 0;
		this.content = document.createElement("div");
		this.content.style.position = "relative";
		this.observer = new ResizeObserver(entries => {
			for (let i = 0; i < entries.length; i++) {
				const entry = entries[i];
				if (entry.target === container) {
					const w = entry.contentRect?.width ?? 0;
					const h = entry.contentRect?.height ?? 0;
					if (w !== this.viewportWidth || h !== this.viewportHeight) {
						this.viewportWidth = w;
						this.viewportHeight = h;
						this.viewportChanged = true;
					}
					continue;
				}
				const idxStr = entry.target.dataset?.listIndex;
				if (idxStr === undefined) continue;
				const boxSize = Array.isArray(entry.borderBoxSize) ? entry.borderBoxSize[0] : entry.borderBoxSize;
				const measured = boxSize?.blockSize > 0 ? boxSize.blockSize : (entry.contentRect?.height || 0);
				if (Number.isFinite(measured) && measured > 0) this.pendingHeights.set(Number(idxStr), measured);
			}
			if (this.frame) return;
			this.frame = requestAnimationFrame(() => { this.frame = 0; this.measure(); });
		});
		this.observer.observe(container);
		container.addEventListener("scroll", () => {
			if (!this.view) return;
			this.view.top = this.logicalScrollTop(container.scrollTop);
			if (this.scrollFrame) return;
			this.scrollFrame = requestAnimationFrame(() => {
				this.scrollFrame = 0;
				if (!this.view) return;
				this.view.top = this.logicalScrollTop(this.container.scrollTop);
				this.update();
			});
		}, { passive: true });
		container.addEventListener("keydown", event => {
			if (event.key !== "Tab" || event.ctrlKey || event.altKey || event.metaKey || !this.view) return;
			const row = event.target.closest("[data-list-index]");
			if (!row) return;
			const buttons = [...row.querySelectorAll("button:not(:disabled)")];
			if (event.target !== buttons[event.shiftKey ? 0 : buttons.length - 1]) return;
			const index = Number(row.dataset.listIndex) + (event.shiftKey ? -1 : 1);
			if (index < 0 || index >= this.view.items.length) return;
			event.preventDefault();
			this.update(index);
			const targetRow = this.rows.get(index);
			if (!targetRow) return;
			const next = targetRow.querySelectorAll("button:not(:disabled)");
			next[event.shiftKey ? next.length - 1 : 0]?.focus();
		});
	}

	totalHeight() {
		return this.offsets.length ? this.offsets[this.offsets.length - 1] : 0;
	}

	physicalHeight(total = this.totalHeight()) {
		return total > VIRTUAL_MAX_SCROLL_HEIGHT ? VIRTUAL_MAX_SCROLL_HEIGHT : total;
	}

	logicalScrollTop(scrollTop = this.container.scrollTop) {
		const total = this.totalHeight();
		if (total <= VIRTUAL_MAX_SCROLL_HEIGHT) return scrollTop;
		const vh = this.viewportHeight || this.container.clientHeight || 0;
		const maxLogical = Math.max(1, total - vh);
		const maxPhysical = Math.max(1, VIRTUAL_MAX_SCROLL_HEIGHT - vh);
		return Math.max(0, Math.min(maxLogical, scrollTop * maxLogical / maxPhysical));
	}

	physicalScrollTop(logicalTop) {
		const total = this.totalHeight();
		if (total <= VIRTUAL_MAX_SCROLL_HEIGHT) return logicalTop;
		const vh = this.viewportHeight || this.container.clientHeight || 0;
		const maxLogical = Math.max(1, total - vh);
		const maxPhysical = Math.max(1, VIRTUAL_MAX_SCROLL_HEIGHT - vh);
		return Math.max(0, Math.min(maxPhysical, logicalTop * maxPhysical / maxLogical));
	}

	virtualOffset(scrollTop, logicalTop) {
		return this.totalHeight() > VIRTUAL_MAX_SCROLL_HEIGHT ? logicalTop - scrollTop : 0;
	}

	set(view) {
		if (view && view === this.view) {
			if (this.offsets.length !== view.items.length + 1) this.layout(this.offsets.length <= view.items.length ? this.offsets.length - 1 : 0);
			this.measure();
			return;
		}
		if (this.scrollFrame) {
			cancelAnimationFrame(this.scrollFrame);
			this.scrollFrame = 0;
		}
		if (this.view) this.view.top = this.logicalScrollTop(this.container.scrollTop);
		for (const row of this.rows.values()) this.observer.unobserve(row);
		this.rows.clear();
		this.pendingHeights.clear();
		this.lastVOff = 0;
		this.content.replaceChildren();
		this.view = view;
		if (!view) { this.container.replaceChildren(); return; }
		this.container.replaceChildren(this.content);
		view.heights ||= new Map();
		this.layout(0);
		const targetTop = view.top || 0;
		this.container.scrollTop = this.physicalScrollTop(targetTop);
		this.update();
	}

	layout(start = 0) {
		const view = this.view;
		if (!view) return;
		const count = view.items.length;
		const needed = count + 1;
		if (this.offsetBuf.length < needed) {
			let cap = Math.max(64, this.offsetBuf.length);
			while (cap < needed) cap *= 2;
			const next = new Float64Array(cap);
			if (start > 0 && this.offsets.length > 0) next.set(this.offsets.subarray(0, Math.min(start + 1, this.offsets.length)));
			this.offsetBuf = next;
		}
		const from = Math.max(0, Math.min(start, count));
		if (from === 0) this.offsetBuf[0] = 0;
		let acc = this.offsetBuf[from];
		const items = view.items;
		const heights = view.heights;
		const fallback = this.rowHeight;
		for (let i = from; i < count; i++) {
			acc += heights.get(items[i]) || fallback;
			this.offsetBuf[i + 1] = acc;
		}
		this.offsets = this.offsetBuf.subarray(0, needed);
		const physH = this.physicalHeight(acc);
		const nextHeight = `${physH}px`;
		if (this.content.style.height !== nextHeight) this.content.style.height = nextHeight;
		const scrollTop = this.container.scrollTop;
		const vOff = this.virtualOffset(scrollTop, this.logicalScrollTop(scrollTop));
		const vOffChanged = vOff !== this.lastVOff;
		this.lastVOff = vOff;
		for (const [index, row] of this.rows) {
			if (index < from && !vOffChanged) continue;
			row.style.transform = `translate3d(0, ${this.offsets[index] - vOff}px, 0)`;
		}
	}

	index(top) {
		let low = 0, high = this.view.items.length;
		const offsets = this.offsets;
		while (low < high) {
			const middle = (low + high) >>> 1;
			if (offsets[middle + 1] <= top) low = middle + 1;
			else high = middle;
		}
		return low;
	}

	measure() {
		const view = this.view;
		if (!view) return;
		const width = this.viewportWidth || this.container.clientWidth;
		const height = this.viewportHeight || this.container.clientHeight;
		if (!width || !height) return;
		const curLogical = this.logicalScrollTop(this.container.scrollTop);
		const anchor = this.index(curLogical), offset = curLogical - this.offsets[anchor];
		let minDirty = Infinity;
		if (view.width !== width) {
			view.width = width;
			view.heights.clear();
			minDirty = 0;
		}
		if (this.pendingHeights.size) {
			for (const [index, measured] of this.pendingHeights) {
				if (index < 0 || index >= view.items.length) continue;
				const item = view.items[index];
				if (view.heights.get(item) !== measured) {
					view.heights.set(item, measured);
					if (index < minDirty) minDirty = index;
				}
			}
			this.pendingHeights.clear();
		} else if (minDirty === 0) {
			for (const [index, row] of this.rows) {
				const measured = row.offsetHeight;
				if (measured > 0) {
					const item = view.items[index];
					if (view.heights.get(item) !== measured) view.heights.set(item, measured);
				}
			}
		}
		this.viewportChanged = false;
		if (minDirty < Infinity) {
			this.layout(minDirty);
			const nextLogical = this.offsets[anchor] + offset;
			const nextPhys = this.physicalScrollTop(nextLogical);
			if (Math.abs(this.container.scrollTop - nextPhys) >= 0.5) this.container.scrollTop = nextPhys;
			view.top = nextLogical;
		}
		this.update();
	}

	update(extra) {
		const view = this.view;
		if (!view) return;
		const height = this.viewportHeight || this.container.clientHeight;
		if (!height) return;
		const scrollTop = this.container.scrollTop;
		const top = this.logicalScrollTop(scrollTop);
		const vOff = this.virtualOffset(scrollTop, top);
		this.lastVOff = vOff;
		const first = this.index(Math.max(0, top - height)), last = Math.min(view.items.length, this.index(top + height * 2) + 1);
		const active = document.activeElement;
		let activeIndex = -1;
		if (active && this.content.contains(active)) {
			const activeRow = active.closest?.("[data-list-index]");
			if (activeRow) {
				const candidate = Number(activeRow.dataset.listIndex);
				if (this.rows.get(candidate) === activeRow) activeIndex = candidate;
			}
		}
		const extraIndex = typeof extra === "number" && extra >= 0 && extra < view.items.length ? extra : -1;
		for (const [index, row] of this.rows) {
			if ((index < first || index >= last) && index !== activeIndex && index !== extraIndex) {
				this.observer.unobserve(row);
				row.remove();
				this.rows.delete(index);
				this.pendingHeights.delete(index);
			}
		}
		const ordered = this._orderedIndices;
		ordered.length = 0;
		const addBeforeA = activeIndex >= 0 && activeIndex < first ? activeIndex : -1;
		const addBeforeB = extraIndex >= 0 && extraIndex < first && extraIndex !== addBeforeA ? extraIndex : -1;
		if (addBeforeA >= 0 && addBeforeB >= 0) {
			if (addBeforeA < addBeforeB) ordered.push(addBeforeA, addBeforeB);
			else ordered.push(addBeforeB, addBeforeA);
		} else if (addBeforeA >= 0) ordered.push(addBeforeA);
		else if (addBeforeB >= 0) ordered.push(addBeforeB);
		for (let index = first; index < last; index++) ordered.push(index);
		const addAfterA = activeIndex >= last ? activeIndex : -1;
		const addAfterB = extraIndex >= last && extraIndex !== addAfterA ? extraIndex : -1;
		if (addAfterA >= 0 && addAfterB >= 0) {
			if (addAfterA < addAfterB) ordered.push(addAfterA, addAfterB);
			else ordered.push(addAfterB, addAfterA);
		} else if (addAfterA >= 0) ordered.push(addAfterA);
		else if (addAfterB >= 0) ordered.push(addAfterB);
		let position = 0;
		for (let s = 0; s < ordered.length; s++) {
			const index = ordered[s];
			let row = this.rows.get(index);
			const y = this.offsets[index] - vOff;
			const transform = `translate3d(0, ${y}px, 0)`;
			if (!row) {
				row = this.render(view.items[index]);
				row.dataset.listIndex = index;
				Object.assign(row.style, { position: "absolute", top: "0", left: "0", right: "0", transform });
				this.rows.set(index, row);
				this.observer.observe(row);
			} else if (row.style.transform !== transform) {
				row.style.transform = transform;
			}
			if (this.content.children[position] !== row) this.content.insertBefore(row, this.content.children[position] || null);
			position++;
		}
		if (active?.isConnected && this.content.contains(active) && document.activeElement !== active) active.focus({ preventScroll: true });
	}
}

export class DocumentDialogs {
	constructor({ document: root = document, titlebar = null, onOpen = null } = {}) {
		Object.assign(this, { document: root, titlebar, onOpen, owner: null, records: new Map(), tabs: new Map(), appStack: [], released: new WeakSet(), inert: new Map(), styles: new Map(), previousFocus: null });
		this.backdrop = this.createBackdrop(1000, false);
		this.appBackdrop = this.createBackdrop(2000, true);
		root.body.append(this.backdrop, this.appBackdrop);
		root.addEventListener("keydown", event => {
			if (event.defaultPrevented) return;
			const application = this.applicationOpen();
			const panel = this.activePanel();
			if (!panel) return;
			if (event.key === "Tab" && !event.ctrlKey && !event.altKey && !event.metaKey) {
				const elements = this.focusables(application ? [panel] : [this.titlebar, panel]);
				const index = elements.indexOf(root.activeElement), direction = event.shiftKey ? -1 : 1;
				const target = index < 0 ? event.shiftKey ? elements.at(-1) : elements[0] : elements[(index + direction + elements.length) % elements.length];
				event.preventDefault();
				if (target) target.focus();
				else panel.focus();
				return;
			}
			if (event.key !== "Escape") return;
			if (root.querySelector?.(":popover-open")) return;
			event.preventDefault();
			event.stopPropagation();
			this.cancel(panel);
		}, true);
		root.addEventListener("focusin", event => {
			const panel = this.activePanel();
			if (!panel) return;
			const target = event.target;
			if (!(target instanceof root.defaultView.Node)) return;
			if (panel.contains(target) || (!this.applicationOpen() && this.titlebar?.contains(target))) return;
			const element = target instanceof root.defaultView.Element ? target : target.parentElement;
			if (element?.closest?.("[popover]")) return;
			this.focus();
		}, true);
		root.defaultView.addEventListener("resize", () => this.paint());
	}

	createBackdrop(zIndex, application) {
		const node = this.document.createElement("div");
		node.className = "document-dialog-backdrop";
		node.hidden = true;
		Object.assign(node.style, { position: "fixed", inset: "0", background: "var(--backdrop)", zIndex: String(zIndex) });
		let target = null;
		const topPanel = () => application ? this.appStack.at(-1) || null : this.current()?.stack.at(-1) || null;
		node.addEventListener("pointerdown", event => {
			event.preventDefault();
			target = topPanel();
			if (!target || !this.records.get(target)?.backdropClose) this.focus();
		});
		node.addEventListener("click", () => {
			const top = topPanel();
			const pressed = target;
			target = null;
			if (top && top === pressed && this.records.get(top)?.backdropClose) this.cancel(top);
		});
		return node;
	}

	activePanel() {
		return this.appStack.at(-1) || this.current()?.stack.at(-1) || null;
	}

	focusables(roots) {
		const selector = "button, input, select, textarea, a[href], [tabindex], [contenteditable=true]";
		return roots.filter(Boolean).flatMap(scope => [...scope.querySelectorAll(selector)])
			.filter(node => node.tabIndex >= 0 && !node.disabled && !node.closest("[inert], [hidden]") && node.getClientRects().length);
	}

	dismissPopovers() {
		for (const node of this.document.querySelectorAll?.(":popover-open") || []) {
			try { node.hidePopover(); } catch {}
		}
	}

	rememberFocus() {
		if (this.activePanel()) return;
		const active = this.document.activeElement;
		this.previousFocus = active && active !== this.document.body && active !== this.document.documentElement ? active : null;
	}

	restorePreviousFocus() {
		if (this.activePanel()) return;
		const saved = this.previousFocus;
		this.previousFocus = null;
		if (saved?.isConnected && typeof saved.focus === "function" && !saved.disabled && !saved.closest?.("[inert], [hidden]")) {
			saved.focus({ preventScroll: true });
		}
	}

	ensureInitial(record, panel) {
		if (!record?.captureInitial) return null;
		if (!record.initial) record.initial = this.snapshot(panel);
		return record.initial;
	}

	register(panel, { shared = true, persistent = false, backdropClose = false } = {}) {
		if (this.records.has(panel)) return panel;
		if (!panel.hasAttribute("tabindex")) panel.tabIndex = -1;
		const record = { show: panel.show.bind(panel), owner: null, application: false, shared, backdropClose, clicks: new WeakMap(), captureInitial: Boolean(shared && !persistent), initial: null };
		this.records.set(panel, record);
		panel.showModal = panel.show = () => this.openFor(this.owner, panel);
		panel.close = value => {
			if (record.application) this.closeApplication(panel, value);
			else this.closeFor(this.owner, panel, value);
		};
		panel.requestClose = value => this.cancel(panel, value);
		panel.addEventListener("click", event => { record.clicks.set(event, this.owner); }, true);
		panel.addEventListener("click", event => {
			if (!record.application && (record.clicks.get(event) !== this.owner || !this.current()?.stack.includes(panel))) event.preventDefault();
		});
		panel.addEventListener("submit", event => {
			if (event.defaultPrevented) return;
			const method = event.submitter?.getAttribute("formmethod") || event.target.getAttribute("method");
			if (method?.toLowerCase() !== "dialog") return;
			event.preventDefault();
			const value = event.submitter?.value || "";
			if (record.application) this.closeApplication(panel, value);
			else this.closeFor(this.owner, panel, value);
		});
		return panel;
	}

	current(tab = this.owner) {
		return tab ? this.tabs.get(tab) : null;
	}

	entry(tab, panel) {
		if (!tab || this.released.has(tab)) throw new Error("文档对话框所属标签不可用");
		this.register(panel);
		if (!this.tabs.has(tab)) this.tabs.set(tab, { entries: new Map(), stack: [] });
		const entries = this.tabs.get(tab).entries;
		if (!entries.has(panel)) {
			const record = this.records.get(panel);
			entries.set(panel, { snapshot: this.ensureInitial(record, panel), setup: [], updates: [], resolve: null, promise: null });
		}
		return entries.get(panel);
	}

	setOwner(tab) {
		if (this.owner === tab) return;
		if (this.owner) this.suspend(this.owner);
		if (tab) this.restore(tab);
	}

	openFor(tab, panel, setup) {
		const entry = this.entry(tab, panel);
		if (setup) entry.setup.push(setup);
		const state = this.tabs.get(tab);
		if (tab === this.owner) this.rememberFocus();
		state.stack = state.stack.filter(value => value !== panel);
		state.stack.push(panel);
		if (tab !== this.owner) return panel;
		this.dismissPopovers();
		this.onOpen?.(panel);
		this.unpaint();
		this.records.get(panel).owner = tab;
		this.prepare(entry, panel);
		if (!this.records.get(panel).shared) this.document.body.append(panel);
		if (!panel.open) this.records.get(panel).show();
		this.paint();
		this.focus();
		return panel;
	}

	request(panel, tab = this.owner, setup) {
		if (!tab || this.released.has(tab)) return Promise.resolve(null);
		const entry = this.entry(tab, panel);
		if (entry.promise) return entry.promise;
		entry.promise = new Promise(resolve => { entry.resolve = resolve; });
		const promise = entry.promise;
		this.openFor(tab, panel, setup);
		return promise;
	}

	updateFor(tab, panel, setup) {
		if (!tab || this.released.has(tab)) return false;
		const entry = this.current(tab)?.entries.get(panel);
		if (!entry) return false;
		if (tab === this.owner && this.records.get(panel).owner === tab) setup(panel);
		else entry.updates.push(setup);
		return true;
	}

	closeFor(tab, panel, value) {
		const state = this.current(tab), entry = state?.entries.get(panel);
		if (!state?.stack.includes(panel)) return;
		const visible = tab === this.owner;
		const record = this.records.get(panel);
		if (visible) {
			this.unpaint();
			if (value !== undefined) panel.returnValue = String(value);
			panel.removeAttribute("open");
			if (record.initial) entry.snapshot = this.snapshot(panel);
		} else if (record.initial) {
			entry.snapshot = record.initial;
			entry.updates = [];
		}
		const result = value === undefined ? visible ? panel.returnValue : entry.snapshot?.returnValue ?? panel.returnValue : String(value);
		state.stack = state.stack.filter(value => value !== panel);
		const resolve = entry.resolve;
		entry.resolve = entry.promise = null;
		entry.setup = [];
		if (visible) {
			this.paint();
			panel.dispatchEvent(new this.document.defaultView.Event("close"));
			if (this.activePanel()) this.focus();
			else this.restorePreviousFocus();
		}
		resolve?.(result);
	}

	detachOther(panel, owner = this.owner) {
		for (const [tab, state] of this.tabs) {
			if (tab === owner || !state.stack.includes(panel)) continue;
			state.stack = state.stack.filter(value => value !== panel);
			const entry = state.entries.get(panel);
			if (entry) { entry.setup = []; entry.updates = []; }
		}
	}

	cancel(panel, value) {
		if (!panel.open) return;
		const record = this.records.get(panel);
		const event = new this.document.defaultView.Event("cancel", { cancelable: true });
		if (!panel.dispatchEvent(event)) return;
		if (record?.application) this.closeApplication(panel, value);
		else this.closeFor(this.owner, panel, value);
	}

	suspend(tab) {
		if (tab !== this.owner) return;
		this.unpaint();
		for (const [panel, entry] of this.current(tab)?.entries || []) {
			const record = this.records.get(panel);
			if (record.application || record.owner !== tab) continue;
			if (record.initial) entry.snapshot = this.snapshot(panel);
			else if (!record.shared) {
				entry.focus = panel.contains(this.document.activeElement) ? this.document.activeElement : null;
				panel.remove();
			}
			panel.removeAttribute("open");
			if (record.initial) this.applySnapshot(record.initial, panel);
			record.owner = null;
		}
		this.owner = null;
		this.paint();
	}

	restore(tab) {
		if (!tab || this.released.has(tab)) return false;
		if (this.owner === tab) return true;
		if (this.owner) this.suspend(this.owner);
		if (!this.tabs.has(tab)) this.tabs.set(tab, { entries: new Map(), stack: [] });
		this.owner = tab;
		const state = this.current(tab);
		for (const [panel, entry] of state.entries) {
			const record = this.records.get(panel);
			if (record.application) continue;
			if (record.initial) this.applySnapshot(entry.snapshot, panel);
			else if (!record.shared) this.document.body.append(panel);
			record.owner = tab;
		}
		for (const [panel, entry] of state.entries) {
			if (this.records.get(panel).application) continue;
			for (const update of entry.updates.splice(0)) update(panel);
		}
		for (const panel of state.stack) {
			this.prepare(state.entries.get(panel), panel);
			if (!panel.open) this.records.get(panel).show();
		}
		this.paint();
		if (this.activePanel()) this.focus(true);
		else this.previousFocus = null;
		return true;
	}

	release(tab) {
		if (!tab || this.released.has(tab)) return;
		const visible = this.owner === tab;
		if (visible) this.suspend(tab);
		const state = this.current(tab);
		this.tabs.delete(tab);
		this.released.add(tab);
		for (const entry of state?.entries.values() || []) entry.resolve?.(null);
		for (const [panel] of state?.entries || []) {
			const record = this.records.get(panel);
			if (!record.shared) {
				panel.remove();
				this.records.delete(panel);
				continue;
			}
			if (record.application || record.owner !== tab) continue;
			if (record.initial) this.applySnapshot(record.initial, panel);
			record.owner = null;
		}
		state?.entries.clear();
		if (state) state.stack.length = 0;
	}

	showApplication(panel, { allowStacked = false } = {}) {
		this.register(panel);
		if (allowStacked ? this.current()?.stack.includes(panel) : [...this.tabs.values()].some(state => state.stack.includes(panel))) throw new Error("文档对话框正在使用中");
		const record = this.records.get(panel);
		this.rememberFocus();
		this.dismissPopovers();
		this.onOpen?.(panel);
		this.unpaint();
		record.application = true;
		this.appStack = this.appStack.filter(value => value !== panel);
		this.appStack.push(panel);
		if (!panel.open) record.show();
		this.paint();
		this.focus();
	}

	closeApplication(panel, value) {
		const record = this.records.get(panel);
		if (!record?.application) return;
		this.unpaint();
		if (value !== undefined) panel.returnValue = String(value);
		record.application = false;
		this.appStack = this.appStack.filter(item => item !== panel);
		panel.removeAttribute("open");
		this.paint();
		panel.dispatchEvent(new this.document.defaultView.Event("close"));
		if (this.activePanel()) this.focus();
		else this.restorePreviousFocus();
	}

	applicationOpen() {
		return this.appStack.length > 0;
	}

	prepare(entry, panel) {
		for (const setup of entry.setup.splice(0)) setup(panel);
	}

	refreshInitial(panel) {
		const record = this.records.get(panel);
		if (!record?.initial || record.application || panel.open || record.owner) return false;
		const previous = record.initial;
		const next = this.snapshot(panel);
		record.initial = next;
		for (const state of this.tabs.values()) {
			const entry = state.entries.get(panel);
			if (entry && entry.snapshot === previous) entry.snapshot = next;
		}
		return true;
	}

	snapshot(panel) {
		const isOpen = Boolean(panel.open);
		const allNodes = [panel, ...panel.querySelectorAll("*")];
		const scrollNodes = [];
		const nodes = new Array(allNodes.length);
		for (let i = 0; i < allNodes.length; i++) {
			const node = allNodes[i];
			const tag = node.tagName;
			const isFormControl = tag === "INPUT" || tag === "TEXTAREA" || tag === "SELECT" || tag === "OPTION";
			const childNodes = node.childNodes;
			const children = [...childNodes];
			const text = [];
			for (let j = 0; j < childNodes.length; j++) {
				if (childNodes[j].nodeType === 3) text.push([childNodes[j], childNodes[j].data]);
			}
			const attributes = [];
			for (let j = 0; j < node.attributes.length; j++) {
				const attr = node.attributes[j];
				if (node !== panel || attr.name !== "open") attributes.push([attr.name, attr.value]);
			}
			const item = {
				node,
				children,
				attributes,
				value: isFormControl && "value" in node && node.type !== "file" ? node.value : undefined,
				checked: isFormControl ? node.checked : undefined,
				indeterminate: isFormControl ? node.indeterminate : undefined,
				selected: isFormControl ? node.selected : undefined,
				files: tag === "INPUT" && node.type === "file" ? [...node.files] : undefined,
				scrollTop: undefined,
				scrollLeft: undefined,
				selectionStart: tag === "INPUT" || tag === "TEXTAREA" ? node.selectionStart : null,
				selectionEnd: tag === "INPUT" || tag === "TEXTAREA" ? node.selectionEnd : null,
				selectionDirection: tag === "INPUT" || tag === "TEXTAREA" ? node.selectionDirection : null,
				text,
			};
			if (isDialogScrollContainer(node, panel)) {
				if (isOpen) {
					item.scrollTop = node.scrollTop;
					item.scrollLeft = node.scrollLeft;
				} else {
					item.scrollTop = 0;
					item.scrollLeft = 0;
				}
				scrollNodes.push(item);
			}
			nodes[i] = item;
		}
		const focus = panel.contains(this.document.activeElement) ? this.document.activeElement : null;
		const range = this.document.getSelection();
		const selection = !focus?.matches("input, textarea") && range?.anchorNode && panel.contains(range.anchorNode) && panel.contains(range.focusNode)
			? { anchor: range.anchorNode, start: range.anchorOffset, focus: range.focusNode, end: range.focusOffset } : null;
		return { nodes, scrollNodes, focus, selection, returnValue: panel.returnValue };
	}

	applySnapshot(snapshot, panel) {
		panel.removeAttribute("open");
		for (const item of snapshot.nodes) {
			const { node, children, attributes } = item;
			if (node.childNodes.length !== children.length || children.some((child, index) => node.childNodes[index] !== child)) node.replaceChildren(...children);
			for (const attribute of [...node.attributes]) if (!attributes.some(([name]) => name === attribute.name)) node.removeAttribute(attribute.name);
			for (const [name, value] of attributes) if (node.getAttribute(name) !== value) node.setAttribute(name, value);
			for (const [text, value] of item.text) text.data = value;
		}
		for (const item of snapshot.nodes) {
			const { node } = item;
			if (item.value !== undefined && node.tagName !== "SELECT") node.value = item.value;
			for (const key of ["checked", "indeterminate", "selected"]) if (item[key] !== undefined) node[key] = item[key];
			if (item.files !== undefined) {
				setInputFiles(node, item.files);
			}
			if (item.selectionStart != null && typeof node.setSelectionRange === "function") node.setSelectionRange(item.selectionStart, item.selectionEnd, item.selectionDirection);
		}
		for (const item of snapshot.scrollNodes || snapshot.nodes) {
			if (item.scrollTop !== undefined) item.node.scrollTop = item.scrollTop;
			if (item.scrollLeft !== undefined) item.node.scrollLeft = item.scrollLeft;
		}
		panel.returnValue = snapshot.returnValue;
	}

	unpaint() {
		for (const [node, value] of this.inert) node.inert = value;
		this.inert.clear();
		for (const [panel, styles] of this.styles) for (const [name, [value, priority]] of styles) {
			if (value) panel.style.setProperty(name, value, priority);
			else panel.style.removeProperty(name);
		}
		this.styles.clear();
	}

	setInert(node) {
		if (!node || this.inert.has(node)) return;
		this.inert.set(node, node.inert);
		node.inert = true;
	}

	positionPanel(panel, inset, zIndex) {
		const values = { position: "fixed", inset: `${inset}px 0 0`, zIndex: String(zIndex), maxHeight: `calc(100dvh - ${inset + 24}px)`, "--dialog-inset": `${inset}px` };
		const styles = new Map();
		for (const [key, value] of Object.entries(values)) {
			const name = key.replace(/[A-Z]/g, letter => `-${letter.toLowerCase()}`);
			styles.set(name, [panel.style.getPropertyValue(name), panel.style.getPropertyPriority(name)]);
			panel.style.setProperty(name, value);
		}
		this.styles.set(panel, styles);
	}

	paint() {
		this.unpaint();
		const docStack = this.current()?.stack || [];
		const appStack = this.appStack;
		const hasDoc = docStack.length > 0;
		const hasApp = appStack.length > 0;
		this.backdrop.hidden = !hasDoc;
		this.appBackdrop.hidden = !hasApp;
		if (!hasDoc && !hasApp) return;
		const inset = Math.max(0, this.titlebar?.getBoundingClientRect().bottom || 0);
		if (hasDoc) {
			this.backdrop.style.top = `${inset}px`;
			this.backdrop.style.zIndex = String(1000 + (docStack.length - 1) * 2);
			const docTop = docStack.at(-1);
			for (const [index, panel] of docStack.entries()) {
				if (hasApp || panel !== docTop) this.setInert(panel);
				this.positionPanel(panel, inset, 1001 + index * 2);
			}
		}
		if (hasApp) {
			this.appBackdrop.style.top = `${inset}px`;
			this.appBackdrop.style.zIndex = String(2000 + (appStack.length - 1) * 2);
			if (this.titlebar) this.setInert(this.titlebar);
			const appTop = appStack.at(-1);
			for (const [index, panel] of appStack.entries()) {
				if (panel !== appTop) this.setInert(panel);
				this.positionPanel(panel, inset, 2001 + index * 2);
			}
		}
	}

	focus(restore = false) {
		const application = this.applicationOpen();
		const panel = this.activePanel();
		if (!panel) return;
		const candidates = this.focusables([panel]);
		const preferred = candidates.find(node => node.hasAttribute("autofocus")) || candidates[0] || panel;
		if (application) {
			if (!panel.contains(this.document.activeElement)) preferred.focus({ preventScroll: true });
			return;
		}
		const saved = restore ? this.current().entries.get(panel)?.snapshot?.focus || this.current().entries.get(panel)?.focus : null;
		const target = saved?.isConnected && panel.contains(saved) && !saved.disabled && !saved.closest?.("[inert], [hidden]") && saved.getClientRects().length ? saved : preferred;
		if (restore || !panel.contains(this.document.activeElement)) target.focus({ preventScroll: true });
		const selection = restore && this.current().entries.get(panel)?.snapshot?.selection;
		if (selection?.anchor?.isConnected && selection.focus?.isConnected) this.document.getSelection().setBaseAndExtent(selection.anchor, selection.start, selection.focus, selection.end);
		if (restore) {
			const snap = this.current().entries.get(panel)?.snapshot;
			for (const item of snap?.scrollNodes || snap?.nodes || []) {
				if (item.scrollTop !== undefined) item.node.scrollTop = item.scrollTop;
				if (item.scrollLeft !== undefined) item.node.scrollLeft = item.scrollLeft;
			}
		}
	}
}

export class SelectPicker {
	constructor(onOpen, beforeOpen = null) {
		Object.assign(this, { onOpen, beforeOpen, select: null, options: [], active: -1, activeOption: null, selected: -1, activeValue: "", query: "", queryTime: 0, touchClick: false, openSeq: 0, opening: null, resizeObserver: null, ancestorObserver: null, measuredSize: null });
		this.handleScroll = event => {
			if (this.select && !this.list.contains(event.target)) this.sync();
		};
		this.handleResize = () => this.sync();
		this.list = document.createElement("div");
		this.list.className = "dropdown-list";
		this.list.setAttribute("popover", "manual");
		bindDropdownPointer(this.list, index => this.choose(index));
		window.addEventListener("pointerdown", event => {
			if (event.button !== 0) return;
			this.touchClick = false;
			const select = this.targetSelect(event.target);
			if (select && !select.matches(":disabled")) event.preventDefault();
			if ((this.select || this.opening) && event.target !== this.select && !this.list.contains(event.target)) {
				if (select && select === this.opening) return;
				this.close();
			}
		}, true);
		window.addEventListener("pointerup", event => {
			const select = this.targetSelect(event.target);
			if (event.pointerType !== "touch" || !select || select.matches(":disabled")) return;
			event.preventDefault();
			if (this.select === select) this.close();
			else if (this.opening !== select) this.show(select, true);
			this.touchClick = true;
		}, true);
		window.addEventListener("mousedown", event => {
			if (event.button === 0 && this.targetSelect(event.target)) event.preventDefault();
		}, true);
		window.addEventListener("click", event => {
			const select = this.targetSelect(event.target);
			if (!select || select.matches(":disabled")) return;
			event.preventDefault();
			if (this.touchClick) { this.touchClick = false; return; }
			if (this.select === select) this.close();
			else if (this.opening !== select) this.show(select, true);
		}, true);
		window.addEventListener("keydown", event => this.keyDown(event), true);
		window.addEventListener("focusin", event => {
			if (this.select && event.target !== this.select && !this.list.contains(event.target)) this.close();
		});
		window.addEventListener("focusout", event => {
			if (event.target instanceof Element && event.target.dataset.dropdownPointer) delete event.target.dataset.dropdownPointer;
		});
		window.addEventListener("blur", () => this.close());
		window.addEventListener("pagehide", () => this.close());
		document.addEventListener("close", event => {
			const target = this.select || this.opening;
			if (target && event.target.contains(target)) this.close();
		}, true);
		document.addEventListener("reset", event => {
			if ((this.select || this.opening)?.form === event.target) this.close();
		}, true);
		document.addEventListener("change", event => {
			if (event.target === this.select) this.render();
		}, true);
	}

	targetSelect(node) {
		const element = node instanceof Element ? node : node?.parentElement;
		const select = element?.closest("select");
		return select && !select.multiple && !(select.size > 1) ? select : null;
	}

	anchorFor(select) {
		return select?.closest(".tool-split, .toolbar-select") || select;
	}

	canOpen(select) {
		return Boolean(select && select.isConnected && !select.matches(":disabled") && !select.closest("[hidden], [inert], dialog:not([open])") && select.getClientRects().length);
	}

	show(select, pointer = false) {
		if (!this.canOpen(select)) return;
		if (this.opening === select) return;
		this.close();
		const prepared = this.beforeOpen?.(select);
		if (prepared && typeof prepared.then === "function") {
			const seq = ++this.openSeq;
			this.opening = select;
			Promise.resolve(prepared).then(ok => {
				if (this.openSeq !== seq || this.opening !== select) return;
				this.opening = null;
				if (ok !== false) this.open(select, pointer);
			}, () => {
				if (this.openSeq === seq && this.opening === select) this.opening = null;
			});
			return;
		}
		if (prepared === false) return;
		this.open(select, pointer);
	}

	open(select, pointer = false) {
		if (!this.canOpen(select)) return;
		this.onOpen?.();
		if (pointer) select.dataset.dropdownPointer = "true";
		else delete select.dataset.dropdownPointer;
		select.focus({ preventScroll: true });
		if (!this.canOpen(select)) {
			delete select.dataset.dropdownPointer;
			return;
		}
		this.select = select;
		select.dataset.dropdownOpen = "true";
		const anchor = this.anchorFor(select);
		this.list.classList.toggle("toolbar-dropdown", Boolean(anchor.closest(".toolbar, .editor-toolbar")));
		(select.closest("dialog") || document.body).append(this.list);
		this.render();
		if (!this.select) return;
		this.list.showPopover();
		this.position();
		if (!this.select) return;
		this.activate(this.active);
		this.observer = new MutationObserver(() => {
			if (!this.select) return;
			if (!this.canOpen(this.select)) { this.close(); return; }
			this.render();
		});
		this.observer.observe(select, { subtree: true, childList: true, characterData: true, attributes: true });
		this.ancestorObserver = new MutationObserver(() => this.sync());
		for (let node = select.parentElement; node; node = node.parentElement) {
			this.ancestorObserver.observe(node, { attributes: true, attributeFilter: ["hidden", "inert", "open", "disabled"], childList: node === select.parentElement });
		}
		this.resizeObserver = new ResizeObserver(() => this.sync());
		this.resizeObserver.observe(anchor);
		window.addEventListener("scroll", this.handleScroll, true);
		window.addEventListener("resize", this.handleResize);
		window.visualViewport?.addEventListener("resize", this.handleResize);
		window.visualViewport?.addEventListener("scroll", this.handleResize);
	}

	render() {
		const select = this.select;
		if (!select) return;
		const previous = this.options[this.active]?.option;
		const currentOption = select.selectedOptions[0];
		const hiddenPlaceholder = Boolean(currentOption?.hidden || currentOption?.parentElement?.hidden);
		const activeValue = hiddenPlaceholder ? (select.dataset.activeValue || "") : "";
		const changed = this.selected !== select.selectedIndex || this.activeValue !== activeValue;
		this.selected = select.selectedIndex;
		this.activeValue = activeValue;
		this.options = [...select.options].filter(option => !option.hidden && !option.parentElement.hidden).map(option => ({
			option, disabled: option.disabled || option.parentElement.tagName === "OPTGROUP" && option.parentElement.disabled, row: null,
		}));
		if (!this.options.length) { this.close(); return; }
		this.activeOption = null;
		this.measuredSize = null;
		const frag = document.createDocumentFragment();
		let group = null;
		for (const [index, item] of this.options.entries()) {
			const { option, disabled } = item;
			if (option.parentElement.tagName === "OPTGROUP" && group !== option.parentElement) {
				group = option.parentElement;
				const heading = document.createElement("div");
				heading.className = "dropdown-group";
				heading.textContent = group.label;
				frag.append(heading);
			}
			const row = document.createElement("div");
			row.className = "dropdown-option";
			row.dataset.index = String(index);
			row.dataset.disabled = String(disabled);
			row.dataset.selected = "false";
			const label = document.createElement("span");
			label.textContent = option.label;
			row.append(label);
			row.title = option.title;
			item.row = row;
			frag.append(row);
		}
		this.list.replaceChildren(frag);
		const targetOption = changed
			? (hiddenPlaceholder
				? (activeValue ? this.options.find(({ option, disabled }) => !disabled && option.value === activeValue)?.option || null : null)
				: currentOption)
			: previous;
		const selected = targetOption ? this.options.findIndex(({ option, disabled }) => !disabled && option === targetOption) : -1;
		const fallback = hiddenPlaceholder ? -1 : this.options.findIndex(({ disabled }) => !disabled);
		this.activate(selected < 0 ? fallback : selected);
		if (this.list.matches(":popover-open")) this.position();
	}

	sync() {
		const select = this.select;
		if (!select) return;
		if (!this.canOpen(select)) { this.close(); return; }
		if (this.selected !== select.selectedIndex) this.render();
		else this.position();
	}

	position() {
		if (!this.select) return;
		this.measuredSize ||= {};
		if (!positionDropdown(this.list, this.anchorFor(this.select), true, this.measuredSize)) this.close();
	}

	activate(index) {
		this.active = index;
		const next = this.options[index]?.row || null;
		if (this.activeOption && this.activeOption !== next) this.activeOption.dataset.selected = "false";
		this.activeOption = next;
		if (next) {
			next.dataset.selected = "true";
			if (this.list.matches(":popover-open")) next.scrollIntoView({ block: "nearest" });
		}
	}

	choose(index) {
		const select = this.select, item = this.options[index];
		if (!select || select.matches(":disabled") || !item || item.disabled || !select.contains(item.option)) return;
		const changed = select.selectedIndex !== item.option.index;
		select.selectedIndex = item.option.index;
		this.close();
		if (changed || select.dataset.reselect === "true") {
			select.dispatchEvent(new Event("input", { bubbles: true }));
			select.dispatchEvent(new Event("change", { bubbles: true }));
		}
	}

	close() {
		this.openSeq++;
		this.opening = null;
		if (!this.select) return;
		this.observer?.disconnect();
		this.observer = null;
		this.ancestorObserver?.disconnect();
		this.ancestorObserver = null;
		this.resizeObserver?.disconnect();
		this.resizeObserver = null;
		window.removeEventListener("scroll", this.handleScroll, true);
		window.removeEventListener("resize", this.handleResize);
		window.visualViewport?.removeEventListener("resize", this.handleResize);
		window.visualViewport?.removeEventListener("scroll", this.handleResize);
		delete this.select.dataset.dropdownOpen;
		this.list.classList.remove("toolbar-dropdown");
		this.list.hidePopover();
		this.list.remove();
		this.list.replaceChildren();
		this.select = null;
		this.options = [];
		this.active = this.selected = -1;
		this.activeValue = "";
		this.activeOption = null;
		this.measuredSize = null;
		this.query = "";
		this.queryTime = 0;
	}

	keyDown(event) {
		if (event.defaultPrevented || event.isComposing) return;
		this.touchClick = false;
		if (event.ctrlKey || event.metaKey || event.key === "Tab") { this.close(); return; }
		const select = this.targetSelect(event.target);
		if (!select || select.matches(":disabled") || event.altKey && !["ArrowDown", "ArrowUp"].includes(event.key)) return;
		delete select.dataset.dropdownPointer;
		const key = event.key, open = this.select === select;
		if (key === "Escape") {
			if (!open) return;
			this.close();
		} else if (key === "F4" || event.altKey) {
			if (open) this.close();
			else this.show(select);
		} else if (["Enter", " "].includes(key)) {
			if (open) this.choose(this.active);
			else this.show(select);
		} else if (["ArrowDown", "ArrowUp", "Home", "End", "PageDown", "PageUp"].includes(key)) {
			if (!open) this.show(select);
			if (this.select && (open || this.active < 0 || !["ArrowDown", "ArrowUp"].includes(key))) {
				const available = this.options.flatMap(({ disabled }, index) => disabled ? [] : [index]);
				const at = available.indexOf(this.active), direction = ["ArrowUp", "PageUp"].includes(key) ? -1 : 1;
				const step = key.startsWith("Page") ? Math.max(1, Math.floor(this.list.clientHeight / (this.activeOption?.offsetHeight || this.options[0]?.row?.offsetHeight || 32)) - 1) : 1;
				const next = key === "Home" ? 0
					: key === "End" ? available.length - 1
					: at < 0 ? (direction < 0 ? available.length - 1 : 0)
					: Math.max(0, Math.min(available.length - 1, at + direction * step));
				this.activate(available[next] ?? -1);
			}
		} else if (key.length === 1) {
			if (!open) this.show(select);
			const now = performance.now();
			this.query = (now - this.queryTime < 700 ? this.query : "") + key.toLocaleLowerCase();
			this.queryTime = now;
			const repeated = [...this.query].every(value => value === this.query[0]), query = repeated ? this.query[0] : this.query;
			const start = repeated ? this.active + 1 : Math.max(0, this.active);
			for (let offset = 0; offset < this.options.length; offset++) {
				const index = (start + offset) % this.options.length, item = this.options[index];
				if (!item.disabled && item.option.label.trim().toLocaleLowerCase().startsWith(query)) { this.activate(index); break; }
			}
		} else return;
		event.preventDefault();
		event.stopImmediatePropagation();
	}
}

export function setInputFiles(input, files) {
	const view = input.ownerDocument.defaultView, transfer = new view.DataTransfer();
	const native = files.some(file => !(file instanceof view.File));
	for (const file of files) transfer.items.add(file instanceof view.File ? file : new view.File([], file.name, {type: file.type}));
	delete input.files;
	input.files = transfer.files;
	if (native) Object.defineProperty(input, "files", {configurable: true, get() {
		if (input.value) return files;
		delete input.files;
		return input.files;
	}});
}

export function positionDropdown(list, anchor, fit = false, measureCache = null) {
	const rect = anchor.getBoundingClientRect(), viewport = window.visualViewport;
	const left = viewport?.offsetLeft || 0, top = viewport?.offsetTop || 0;
	const width = viewport?.width || window.innerWidth, height = viewport?.height || window.innerHeight;
	if (rect.right <= left || rect.left >= left + width || rect.bottom <= top || rect.top >= top + height) return false;
	const below = top + height - rect.bottom - 12, above = rect.top - top - 12;
	const limit = Math.min(280, Math.max(below, above));
	if (limit < 20) return false;
	const minimum = Math.min(rect.width, width - 16);
	const maxWidth = width - 16;
	const nextWidth = fit ? "max-content" : `${minimum}px`;
	const nextMinWidth = `${minimum}px`;
	const nextMaxWidth = `${maxWidth}px`;
	const nextMaxHeight = `${limit}px`;
	if (list.style.width !== nextWidth) list.style.width = nextWidth;
	if (list.style.minWidth !== nextMinWidth) list.style.minWidth = nextMinWidth;
	if (list.style.maxWidth !== nextMaxWidth) list.style.maxWidth = nextMaxWidth;
	if (list.style.maxHeight !== nextMaxHeight) list.style.maxHeight = nextMaxHeight;
	const cacheHit = measureCache
		&& measureCache.fit === fit
		&& measureCache.minWidth === minimum
		&& measureCache.maxWidth === maxWidth
		&& measureCache.maxHeight === limit
		&& measureCache.width > 0
		&& measureCache.height > 0;
	const size = cacheHit ? measureCache : list.getBoundingClientRect();
	if (!cacheHit && measureCache && size.width > 0 && size.height > 0) {
		measureCache.fit = fit;
		measureCache.minWidth = minimum;
		measureCache.maxWidth = maxWidth;
		measureCache.maxHeight = limit;
		measureCache.width = size.width;
		measureCache.height = size.height;
	}
	const preferredLeft = fit && anchor.closest(".toolbar, .editor-toolbar") && size.width > rect.width
		? rect.left + (rect.width - size.width) / 2
		: rect.left;
	const nextLeft = `${Math.max(left + 8, Math.min(preferredLeft, left + width - size.width - 8))}px`;
	const nextTop = `${below >= size.height || below >= above ? rect.bottom + 4 : rect.top - size.height - 4}px`;
	if (list.style.left !== nextLeft) list.style.left = nextLeft;
	if (list.style.top !== nextTop) list.style.top = nextTop;
	return true;
}

export function bindDropdownPointer(list, choose, onInteractEnd = null) {
	let interacting = false;
	const stop = restoreFocus => {
		if (!interacting) return;
		interacting = false;
		window.removeEventListener("pointerup", onUp, true);
		window.removeEventListener("pointercancel", onUp, true);
		window.removeEventListener("mouseup", onUp, true);
		window.removeEventListener("pointermove", onMove, true);
		window.removeEventListener("pointerdown", onOutsideDown, true);
		if (restoreFocus) onInteractEnd?.();
	};
	const onUp = () => stop(true);
	const onMove = event => {
		if (event.pointerType !== "touch" && (event.buttons & 1) === 0) stop(true);
	};
	const onOutsideDown = event => {
		if (!list.contains(event.target)) stop(false);
	};
	const start = () => {
		if (interacting || !onInteractEnd) return;
		interacting = true;
		window.addEventListener("pointerup", onUp, true);
		window.addEventListener("pointercancel", onUp, true);
		window.addEventListener("mouseup", onUp, true);
		window.addEventListener("pointermove", onMove, true);
		window.addEventListener("pointerdown", onOutsideDown, true);
	};
	list.addEventListener("pointerdown", event => {
		if (event.pointerType !== "touch" && event.target.closest("[data-index]")) {
			event.preventDefault();
			return;
		}
		start();
	});
	list.addEventListener("mousedown", event => {
		if (event.target.closest("[data-index]")) {
			event.preventDefault();
			return;
		}
		start();
	});
	list.addEventListener("click", event => {
		const option = event.target.closest("[data-index]");
		if (option) choose(Number(option.dataset.index));
	});
	return {
		isInteracting: () => interacting,
		reset: () => stop(false),
	};
}

const KNOWN_DOCUMENT_EXT_RE = /\.(ofd|pdf|xps|oxps|docx|docm|dotx|dotm|xlsx|xlsm|xltx|xltm|pptx|pptm|potx|potm|ppsx|ppsm|html|htm)$/i;

export function stripDocumentExtensions(name) {
	let base = String(name || "").trim();
	if (!base) return "";
	let stripped = false;
	while (KNOWN_DOCUMENT_EXT_RE.test(base)) {
		const next = base.replace(KNOWN_DOCUMENT_EXT_RE, "");
		if (!next) break;
		base = next;
		stripped = true;
	}
	if (!stripped) {
		const next = base.replace(/\.[a-zA-Z][a-zA-Z0-9_-]{0,9}$/, "");
		if (next) base = next;
	}
	return base;
}

export function sanitizeFileName(name, fallback = "未命名") {
	return String(name || "").replace(/[\\/:*?"<>|\u0000-\u001f]+/g, "_").trim().replace(/[. ]+$/g, "").trim() || fallback;
}

export function randomID() {
	if (typeof crypto?.randomUUID === "function") return crypto.randomUUID();
	const bytes = new Uint8Array(16);
	crypto.getRandomValues(bytes);
	bytes[6] = bytes[6] & 0x0f | 0x40;
	bytes[8] = bytes[8] & 0x3f | 0x80;
	const hex = Array.from(bytes, byte => byte.toString(16).padStart(2, "0")).join("");
	return `${hex.slice(0, 8)}-${hex.slice(8, 12)}-${hex.slice(12, 16)}-${hex.slice(16, 20)}-${hex.slice(20)}`;
}
