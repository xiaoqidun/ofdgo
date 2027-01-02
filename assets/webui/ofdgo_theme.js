(() => {
	const root = document.documentElement;
	const preference = matchMedia("(prefers-color-scheme: dark)");
	const configStorageKey = "ofdgo.config";
	function defaultIntelligence() {
		return {
			enabled: false,
			current: "Google Gemini",
			profiles: [{
				name: "Google Gemini",
				protocol: "gemini",
				endpoint: "https://generativelanguage.googleapis.com/v1",
				key: "",
				model: "",
			}],
		};
	}
	function normalizeIntelligence(raw) {
		const base = defaultIntelligence();
		if (!raw || typeof raw !== "object") return base;
		base.enabled = Boolean(raw.enabled);
		if (!Array.isArray(raw.profiles)) return base;
		const seen = new Set();
		const out = [];
		for (const src of raw.profiles) {
			if (!src || typeof src !== "object") continue;
			const name = String(src.name || "").trim();
			if (!name || seen.has(name)) continue;
			seen.add(name);
			const protocol = ["gemini", "openai", "anthropic"].includes(src.protocol) ? src.protocol : "gemini";
			const endpoint = String(src.endpoint || "").trim().replace(/\/+$/, "");
			const key = String(src.key || "").trim();
			const profile = {
				name,
				protocol,
				endpoint,
				key,
				model: String(src.model || "").trim(),
			};
			if (src.hasKey === true && !key) profile.hasKey = true;
			out.push(profile);
		}
		base.profiles = out;
		const current = String(raw.current || "").trim();
		base.current = out.length ? (seen.has(current) ? current : out[0].name) : "";
		return base;
	}
	function defaultConfig() {
		return {
			appearance: { theme: "system" },
			compatibility: { pathCase: "strict", imageMask: "strict", stampBackground: "keep", stampBlend: "normal", stampOpacity: 100 },
			intelligence: defaultIntelligence(),
		};
	}
	function normalizeConfig(raw) {
		const base = defaultConfig();
		if (!raw || typeof raw !== "object") return base;
		if (raw.appearance && typeof raw.appearance === "object") {
			if (["system", "light", "dark"].includes(raw.appearance.theme)) base.appearance.theme = raw.appearance.theme;
		}
		if (raw.compatibility && typeof raw.compatibility === "object") {
			const parsedOpacity = Number(raw.compatibility.stampOpacity);
			const stampOpacity = Number.isFinite(parsedOpacity) && parsedOpacity >= 1 && parsedOpacity <= 100 ? Math.round(parsedOpacity) : 100;
			base.compatibility = {
				pathCase: raw.compatibility.pathCase === "ignore" ? "ignore" : "strict",
				imageMask: raw.compatibility.imageMask === "relaxed" ? "relaxed" : "strict",
				stampBackground: raw.compatibility.stampBackground === "transparent" ? "transparent" : "keep",
				stampBlend: raw.compatibility.stampBlend === "multiply" ? "multiply" : "normal",
				stampOpacity,
			};
		}
		if (raw.intelligence && typeof raw.intelligence === "object") {
			base.intelligence = normalizeIntelligence(raw.intelligence);
		}
		return base;
	}
	function readConfig() {
		try {
			const raw = localStorage.getItem(configStorageKey);
			if (raw) return normalizeConfig(JSON.parse(raw));
		} catch {}
		return defaultConfig();
	}
	function writeConfig(patch) {
		const current = readConfig();
		const next = normalizeConfig({
			appearance: patch?.appearance ? { ...current.appearance, ...patch.appearance } : current.appearance,
			compatibility: patch?.compatibility ? { ...current.compatibility, ...patch.compatibility } : current.compatibility,
			intelligence: patch?.intelligence !== undefined ? patch.intelligence : current.intelligence,
		});
		try { localStorage.setItem(configStorageKey, JSON.stringify(next, null, 2)); } catch {}
		return next;
	}
	window.ofdgoConfig = { storageKey: configStorageKey, read: readConfig, write: writeConfig, defaultIntelligence, normalizeIntelligence };
	let mode = root.dataset.themeMode || "";
	let material = root.dataset.windowChoice || "solid";
	let hostDark = typeof window.__OFDGO_HOST_DARK__ === "boolean" ? window.__OFDGO_HOST_DARK__ : null;
	let host = null, report = null, pending = Promise.resolve(), revision = 0, committed = null, unsubscribeTheme = null, initialized = false;
	const boundMaterialButtons = new WeakSet();
	let themeMeta = null;
	function applyInitialCompactLayout() {
		const isCompact = () => matchMedia("(min-width: 1px) and (max-width: 900px)").matches;
		if (!isCompact()) return;
		let done = false;
		const hideDrawers = () => {
			if (done || root.dataset.sidebarReady === "1") return true;
			if (!document.body) return false;
			done = true;
			if (!isCompact()) return true;
			document.body.setAttribute("data-hide-pages", "");
			document.body.setAttribute("data-hide-meta", "");
			return true;
		};
		if (hideDrawers()) return;
		if (typeof MutationObserver === "function") {
			const observer = new MutationObserver(() => {
				if (hideDrawers()) observer.disconnect();
			});
			observer.observe(root, { childList: true });
			document.addEventListener("DOMContentLoaded", () => {
				observer.disconnect();
				hideDrawers();
			}, { once: true });
		} else if (document.readyState === "loading") {
			document.addEventListener("DOMContentLoaded", hideDrawers, { once: true });
		}
	}
	applyInitialCompactLayout();
	function setRootPropIfChanged(name, value) {
		if (root.style.getPropertyValue(name).trim() !== value) root.style.setProperty(name, value);
	}
	function applyInitialTitleBarInfo(info) {
		if (!info || typeof info !== "object" || !(info.height > 0)) return;
		const h = `${info.height}px`;
		const l = `${info.left || 0}px`;
		const r = `${info.right || 0}px`;
		setRootPropIfChanged("--titlebar-height", h);
		setRootPropIfChanged("--titlebar-left", l);
		setRootPropIfChanged("--titlebar-right", r);
		setRootPropIfChanged("--ofdgo-titlebar-height", h);
		setRootPropIfChanged("--ofdgo-titlebar-left-inset", l);
		setRootPropIfChanged("--ofdgo-titlebar-right-inset", r);
		const syncBar = () => {
			const bar = document.getElementById("documentTitleBar");
			if (!bar) return false;
			if (typeof info.active === "boolean" && !bar.hasAttribute("data-active")) bar.dataset.active = String(info.active);
			if (typeof info.maximized === "boolean" && !bar.hasAttribute("data-maximized")) bar.dataset.maximized = String(info.maximized);
			return true;
		};
		if (!syncBar() && document.readyState === "loading") {
			document.addEventListener("DOMContentLoaded", syncBar, { once: true });
		}
	}
	if (window.__OFDGO_TITLEBAR_INFO__) applyInitialTitleBarInfo(window.__OFDGO_TITLEBAR_INFO__);
	if (!mode) mode = readConfig().appearance.theme;
	if (!["system", "light", "dark"].includes(mode)) mode = "system";
	function apply() {
		root.dataset.themeMode = mode;
		const dark = mode === "system" ? (hostDark !== null ? hostDark : preference.matches) : mode === "dark";
		const nextTheme = dark ? "dark" : "light";
		const switched = initialized && document.readyState !== "loading" && Boolean(root.dataset.theme && root.dataset.theme !== nextTheme);
		if (switched) root.setAttribute("data-theme-switching", "");
		root.dataset.theme = nextTheme;
		themeMeta ||= document.querySelector('meta[name="theme-color"]');
		const nextColor = dark ? "#222528" : "#fbfcfd";
		if (themeMeta && themeMeta.content !== nextColor) themeMeta.content = nextColor;
		for (const button of document.querySelectorAll("[data-theme-choice]")) button.dataset.pressed = String(button.dataset.themeChoice === mode);
		for (const button of document.querySelectorAll("[data-material-choice]")) button.dataset.pressed = String(button.dataset.materialChoice === material);
		if (switched) {
			void root.offsetHeight;
			root.removeAttribute("data-theme-switching");
		}
		initialized = true;
	}
	function sync() {
		if (!host) return;
		const value = { theme: mode, dark: root.dataset.theme === "dark", material };
		const current = ++revision;
		pending = pending.then(() => host.call("appearance", value)).then(() => { committed = value; }).catch(error => {
			if (current === revision) {
				mode = committed.theme;
				material = committed.material;
				apply();
			}
			report(error);
		});
	}
	async function flush() {
		let current;
		do {
			current = pending;
			await current;
		} while (current !== pending);
	}
	function set(value) {
		mode = value;
		apply();
		if (!host) writeConfig({ appearance: { theme: mode } });
		sync();
	}
	preference.addEventListener("change", () => {
		if (mode !== "system" || host && hostDark !== null) return;
		apply();
		sync();
	});
	window.addEventListener("storage", event => {
		if (host || event.key !== configStorageKey && event.key !== null) return;
		mode = readConfig().appearance.theme;
		apply();
	});
	window.ofdgoTheme = { set, flush, connect(value, onError) {
		host = value;
		report = onError;
		if (typeof window.__OFDGO_HOST_DARK__ === "boolean") hostDark = window.__OFDGO_HOST_DARK__;
		unsubscribeTheme?.();
		unsubscribeTheme = host?.bridge?.on?.("ofdgo.systemTheme", payload => {
			const dark = typeof payload === "boolean" ? payload : typeof payload?.dark === "boolean" ? payload.dark : null;
			if (dark === null) return;
			hostDark = dark;
			if (mode === "system") apply();
		}) || null;
		const materials = (root.dataset.windowMaterials || "").split(",");
		if (host && materials.length > 1) {
			document.querySelector(".appearance-material").hidden = false;
			for (const button of document.querySelectorAll("[data-material-choice]")) {
				button.hidden = !materials.includes(button.dataset.materialChoice);
				if (!boundMaterialButtons.has(button)) {
					boundMaterialButtons.add(button);
					button.addEventListener("click", () => { material = button.dataset.materialChoice; apply(); sync(); });
				}
			}
		}
		apply();
		if (hostDark === null) sync();
	}};
	apply();
	committed = { theme: mode, material };
})();
