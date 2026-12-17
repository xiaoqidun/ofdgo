import { aiFetch, aiStream, nativeHost } from "./ofdgo_host.js";

const MODELS_KEY = "ofdgo.intelligence.models";
const GEMINI_ENDPOINT = "https://generativelanguage.googleapis.com/v1";
const MAX_AGENT_STEPS = 12;
const CONTEXT_CHAR_LIMIT = 120000;
const TOOL_FOLD_CHAR_LIMIT = 2400;
const READ_PAGES_CHAR_BUDGET = 28000;
const KEEP_RECENT_TURNS = 4;
const MAX_IN_TURN_IMAGES = 2;
const PT_TO_MM = 25.4 / 72;
const unsupportedVision = new Set();

const AI_PRESETS = [
	{ id: "custom", label: "自由配置", protocol: "openai", endpoint: "" },
	{ id: "gemini", label: "Google Gemini", protocol: "gemini", endpoint: GEMINI_ENDPOINT },
	{ id: "deepseek-openai", label: "DeepSeek (OpenAI)", protocol: "openai", endpoint: "https://api.deepseek.com/v1" },
	{ id: "deepseek-anthropic", label: "DeepSeek (Anthropic)", protocol: "anthropic", endpoint: "https://api.deepseek.com/anthropic/v1" },
];

const FONT_ALIASES = [
	["方正小标宋简体", "方正小标宋", "fzxbsjw", "小标宋"],
	["仿宋_gb2312", "仿宋gb2312", "仿宋", "fangsong", "stfangsong"],
	["楷体_gb2312", "楷体gb2312", "楷体", "kaiti", "stkaiti"],
	["黑体", "simhei", "heiti", "stheiti", "pingfang"],
	["宋体", "simsun", "nsimsun", "songti", "stsong", "新宋体"],
	["微软雅黑", "microsoftyahei", "msyh", "雅黑"],
	["等线", "dengxian"],
	["思源黑体", "notosanssc", "sourcehansans"],
	["思源宋体", "notoserifsc", "sourcehanserif"],
	["隶书", "lisu", "simli"],
	["幼圆", "youyuan"],
];

const AI_PROMPTS = {
	testPing: "Say OK",
	omittedImage: "[历史页面图已省略]",
	unsupportedVision: "[当前模型不支持看图，请改用读取页面文本或对象工具]",
	imagePreviewLabel: "页面预览图：",
	foldLongText(text) {
		const raw = String(text || "");
		if (raw.length <= TOOL_FOLD_CHAR_LIMIT) return raw;
		return `${raw.slice(0, 1000)}...(已省略${raw.length - 1000}字)`;
	},
	buildSystemPrompt(visionEnabled, summary = "") {
		const rules = [
			"页面坐标与间距单位mm，字号与行距单位pt（二号22/三号16/四号14/小四12/五号10.5），页码从1开始，颜色用#RRGGBB。",
			"仅在未打开文档或用户明确要求另建时调用create_document，同一轮勿重复新建文档重排；成篇排版优先用append_flow_content自动分页续表，并结合可用字体区分标题与正文字体（公文可参考国家标准公文版式）。",
			"多步操作按依赖顺序执行（先建文档或增页，再排版、加水印、设眉脚或目录）；编辑改删前先查询定位，阅读态解读文档优先调用读取文本、发票与截页工具，尽量合并调用，定位核对时调用navigate_page。",
			"以工具真实返回为准，不编造文档内容；工具报错时按原因修正参数或如实说明，不重复无效调用。",
		];
		if (visionEnabled) rules.push("完成复杂排版、表格或公文后，可调用inspect_page_image自查版面并微调。");
		rules.push("用简洁中文回复结果，不加多余表情符号。");
		const lines = [
			"你是OFDGo智能体，直接调用工具解读、检索、排版与编辑当前OFD/PDF/XPS文档，编辑操作实时呈现在画布且每步均可由编辑器撤销。",
			"原则：",
			...rules.map((r, i) => `${i + 1}.${r}`),
		];
		if (summary) lines.push("", "[早期对话摘要]", summary);
		return lines.join("\n");
	},
	buildContextHeader(cur, fonts) {
		const fontHint = fonts.length ? `可用字体：${fonts.join("、")}。` : "";
		return cur.doc
			? `文件：${cur.doc.name || "未命名"}，标题：${cur.doc.title || "-"}，当前：第${cur.pageIndex + 1}页（共${cur.doc.pageCount}页），${cur.editing ? "编辑状态" : "阅读状态"}。${fontHint}`
			: `未打开文档。${fontHint}`;
	},
	buildUserTurn(ctxHeader, userText) {
		return ctxHeader ? `[当前]\n${ctxHeader}\n\n[请求]\n${userText}` : userText;
	},
	buildResumeTurn(ctxHeader, userText, steps) {
		const base = AI_PROMPTS.buildUserTurn(ctxHeader, userText);
		if (!steps.length) return base;
		return `${base}\n\n[本轮已完成]\n${steps.join("、")}\n\n历史对话已压缩，请基于当前文档继续未完成步骤，切勿重复新建文档或重复写入已完成内容。`;
	},
	buildCompactPrompt(summary, transcript) {
		return [
			"请将以下文档编辑对话历史压缩为800至1200字的高保真中文摘要，完整保留：1）用户核心目标、格式规范与具体参数约定；2）文档关键结构、已完成的修改及对象/页码信息；3）待办或未完事项。仅输出摘要正文。",
			summary ? `[已有摘要]\n${summary}` : "",
			transcript ? `[近期记录]\n${transcript}` : "",
		].filter(Boolean).join("\n\n");
	},
	buildFallbackSummary(summary, records) {
		const parts = [];
		if (summary) parts.push(summary.slice(0, 1600));
		for (const rec of records) {
			const steps = rec.steps?.length ? `（${rec.steps.slice(0, 12).join("、")}）` : "";
			parts.push(`用户：${String(rec.user || "").slice(0, 300)}${steps}；回复：${String(rec.reply || "").slice(0, 360)}`);
		}
		return parts.join("\n").slice(0, 4000);
	},
};

function ptToMM(pt) {
	const n = Number(pt);
	if (!Number.isFinite(n) || n <= 0) return 0;
	return Math.round(n * 2) / 2 * PT_TO_MM;
}

function mmToPt(mm) {
	const n = Number(mm);
	if (!Number.isFinite(n) || n <= 0) return 0;
	return Math.round((n / PT_TO_MM) * 2) / 2;
}

function clampPage(raw, total, fallback = 1) {
	const maxPage = Math.max(1, Number(total) || 1);
	const n = Number(raw) || fallback;
	return Math.max(1, Math.min(maxPage, Math.trunc(n)));
}

function normFontKey(name) {
	return String(name || "").toLowerCase().replace(/[\s_-]+/g, "");
}

function findFontChoice(fonts, requested) {
	const enabled = (fonts || []).filter(f => f && !f.disabled);
	if (!enabled.length) return null;
	const q = normFontKey(requested);
	if (!q) return null;
	const keysOf = f => [f.name, f.fullName, f.family, f.fontName, f.id?.startsWith("embedded:") ? f.id.slice(9) : ""].map(normFontKey).filter(Boolean);
	for (const f of enabled) {
		if (keysOf(f).includes(q)) return f;
	}
	const group = FONT_ALIASES.find(g => g.some(a => normFontKey(a) === q || q.includes(normFontKey(a))));
	if (group) {
		for (const alias of group) {
			const ak = normFontKey(alias);
			const hit = enabled.find(f => keysOf(f).includes(ak));
			if (hit) return hit;
		}
		for (const alias of group) {
			const ak = normFontKey(alias);
			const hit = enabled.find(f => keysOf(f).some(k => k.includes(ak)));
			if (hit) return hit;
		}
	}
	return enabled.find(f => keysOf(f).some(k => k.includes(q) || q.includes(k))) || null;
}

function pickPromptFontNames(fonts, limit = 16) {
	const enabled = (fonts || []).filter(f => f && !f.disabled);
	const priority = FONT_ALIASES.flat().map(normFontKey);
	const seen = new Set();
	const primary = [];
	const rest = [];
	for (const f of enabled) {
		const label = String(f.name || f.fullName || f.family || "").trim();
		if (!label || seen.has(label)) continue;
		seen.add(label);
		const k = normFontKey(label);
		if (f.embedded || priority.some(p => k === p || k.includes(p))) primary.push(label);
		else rest.push(label);
	}
	return [...primary, ...rest].slice(0, limit);
}

function serializeOutlines(items, depth = 0, limit = { count: 0 }) {
	if (!Array.isArray(items) || depth > 6) return [];
	const out = [];
	for (let i = 0; i < items.length && limit.count < 80; i++) {
		const it = items[i];
		limit.count++;
		const node = { index: i, title: it?.title || "", page: it?.page || 0 };
		if (Array.isArray(it?.children) && it.children.length) {
			node.children = serializeOutlines(it.children, depth + 1, limit);
		}
		out.push(node);
	}
	return out;
}

function formatPageScope(raw, total) {
	const s = String(raw || "").trim();
	if (!s) return `共${total || 1}页`;
	return s.startsWith("第") ? s : `第${s}页`;
}

function bytesToBase64(bytes) {
	const arr = bytes instanceof Uint8Array ? bytes : new Uint8Array(bytes);
	let bin = "";
	const chunk = 0x8000;
	for (let i = 0; i < arr.length; i += chunk) {
		bin += String.fromCharCode(...arr.subarray(i, i + chunk));
	}
	return btoa(bin);
}

const AI_TOOLS = [
	{
		name: "get_document_info",
		label: () => "读取文档",
		description: "获取当前文档概况：文件名、标题、作者、页数、每页尺寸(mm)、当前页、编辑态、选中对象与眉脚状态。",
		parameters: { type: "object", properties: {} },
		async run(ctx) {
			const st = ctx.getState();
			if (!st.doc) return { detail: "未打开", result: { opened: false, availableFonts: await ctx.listAvailableFonts(40) } };
			return {
				detail: `共${st.doc.pageCount}页`,
				result: {
					opened: true,
					name: st.doc.name || "",
					title: st.doc.title || "",
					author: st.doc.author || "",
					subject: st.doc.subject || "",
					editing: Boolean(st.editing),
					currentPage: st.pageIndex + 1,
					pageCount: st.doc.pageCount,
					pages: (st.doc.pages || []).slice(0, 50).map((p, i) => ({ page: i + 1, width: p.width, height: p.height })),
					availableFonts: await ctx.listAvailableFonts(40),
					selectedObjects: ctx.getSelectedObjects(),
					hasHeaderFooter: Boolean(st.lastHeaderFooterResult?.rules?.length),
					outlineCount: Array.isArray(st.doc.outlines) ? st.doc.outlines.length : 0,
				},
			};
		},
	},
	{
		name: "read_pages_text",
		label: () => "读取文本",
		description: "按页码范围读取文档纯文本（单次最多10页）。",
		parameters: {
			type: "object",
			properties: {
				startPage: { type: "integer", description: "起始页，默认1" },
				endPage: { type: "integer", description: "结束页(含，默认同起始页)" },
			},
		},
		async run(ctx, args) {
			const st = ctx.requireDoc();
			const start = clampPage(args.startPage, st.doc.pageCount, 1);
			const end = Math.max(start, Math.min(st.doc.pageCount, Math.min(start + 9, clampPage(args.endPage, st.doc.pageCount, start))));
			const perPageLimit = Math.min(8000, Math.max(2400, Math.floor(READ_PAGES_CHAR_BUDGET / (end - start + 1))));
			const pages = [];
			let remaining = READ_PAGES_CHAR_BUDGET;
			let truncated = false;
			for (let p = start; p <= end; p++) {
				const raw = String(await ctx.callWASM("ofdgoPagesText", p - 1, p - 1) || "");
				const limit = Math.min(perPageLimit, Math.max(0, remaining));
				const text = raw.slice(0, limit);
				if (raw.length > text.length) truncated = true;
				remaining -= text.length;
				pages.push({ page: p, text });
			}
			return { detail: start === end ? `第${start}页` : `第${start}-${end}页`, result: { totalPages: st.doc.pageCount, truncated, pages } };
		},
	},
	{
		name: "search_text",
		label: () => "检索文本",
		description: "全文关键词或正则检索，返回命中页码、片段与毫米坐标框。",
		parameters: {
			type: "object",
			properties: {
				query: { type: "string", description: "关键词或正则" },
				regex: { type: "boolean" },
				caseSensitive: { type: "boolean" },
			},
			required: ["query"],
		},
		async run(ctx, args) {
			const st = ctx.requireDoc();
			const query = String(args.query || "");
			if (!query) throw new Error("缺少关键词");
			const opts = { regex: Boolean(args.regex), caseSensitive: Boolean(args.caseSensitive), wholeWord: false, crossLine: true };
			const raw = await ctx.callWASM("ofdgoSearchPages", 0, st.doc.pageCount, query, 50, opts);
			const list = Array.isArray(raw) ? raw : [];
			const matches = list.slice(0, 30).map(m => {
				const b = m.boxes?.[0];
				return {
					page: (m.page ?? 0) + 1,
					text: m.text || "",
					context: `${m.before || ""}${m.text || ""}${m.after || ""}`,
					box: b ? { x: b.X, y: b.Y, w: b.W, h: b.H } : null,
				};
			});
			return { detail: `共${list.length}处`, result: { total: list.length, matches } };
		},
	},
	{
		name: "list_page_objects",
		label: () => "读取对象",
		description: "列出指定页可编辑对象（ID、类型、毫米坐标框、字号pt与文字预览，仅编辑态可用）。",
		parameters: {
			type: "object",
			properties: {
				page: { type: "integer", description: "页码，默认当前页" },
			},
		},
		async run(ctx, args) {
			const st = ctx.requireDoc();
			if (!st.editing) throw new Error("仅编辑态可用");
			const page = clampPage(args.page, st.doc.pageCount, st.pageIndex + 1);
			const res = await ctx.callWASM("ofdgoPageObjects", page - 1, true);
			const objs = (res?.objects || []).slice(0, 80).map(o => ({
				id: o.id, type: o.type, x: o.x, y: o.y, width: o.width, height: o.height, fontSize: o.size ? mmToPt(o.size) : 0, text: o.text || "",
			}));
			return { detail: `共${res?.objects?.length || 0}项`, result: { page, total: res?.objects?.length || 0, objects: objs } };
		},
	},
	{
		name: "get_outlines",
		label: () => "读取目录",
		description: "读取文档目录大纲树（节点索引路径、标题与目标页码）。",
		parameters: { type: "object", properties: {} },
		async run(ctx) {
			const st = ctx.requireDoc();
			const tree = serializeOutlines(st.doc.outlines || []);
			return { detail: `共${tree.length}项`, result: { outlines: tree } };
		},
	},
	{
		name: "get_invoices",
		label: () => "读取发票",
		description: "读取OFD内嵌电子发票全部结构化字段与明细。",
		parameters: { type: "object", properties: {} },
		async run(ctx) {
			ctx.requireDoc();
			const data = await ctx.callWASM("ofdgoInvoices");
			const list = Array.isArray(data?.report?.invoices) ? data.report.invoices : [];
			return { detail: `共${list.length}项`, result: { count: list.length, invoices: list, issues: data?.report?.issues || [] } };
		},
	},
	{
		name: "inspect_page_image",
		label: () => "截取页面",
		visionOnly: true,
		description: "截取指定页PNG图像以视觉检视排版、表格或印章布局。",
		parameters: {
			type: "object",
			properties: {
				page: { type: "integer", description: "页码，默认当前页" },
			},
		},
		async run(ctx, args) {
			const st = ctx.requireDoc();
			const pageIdx = clampPage(args.page, st.doc.pageCount, st.pageIndex + 1) - 1;
			const exported = await ctx.callWASM("ofdgoExportPage", pageIdx, "png", 120, st.renderBackend || "auto", null);
			const pngBytes = exported?.blob ? new Uint8Array(await exported.blob.arrayBuffer()) : null;
			if (!pngBytes?.length) throw new Error("截页失败");
			return {
				detail: `第${pageIdx + 1}页`,
				result: { page: pageIdx + 1, width: st.doc.pages[pageIdx].width, height: st.doc.pages[pageIdx].height },
				imageBase64: bytesToBase64(pngBytes),
			};
		},
	},
	{
		name: "navigate_page",
		label: () => "定位页面",
		description: "跳转到指定页，可选同时闪烁高亮毫米坐标框。",
		parameters: {
			type: "object",
			properties: {
				page: { type: "integer" },
				box: {
					type: "object",
					properties: { x: { type: "number" }, y: { type: "number" }, w: { type: "number" }, h: { type: "number" } },
				},
			},
			required: ["page"],
		},
		async run(ctx, args) {
			const st = ctx.requireDoc();
			const page = clampPage(args.page, st.doc.pageCount, 1);
			await ctx.navigatePage(page - 1, args.box, true);
			return { detail: `第${page}页`, result: { ok: true, page } };
		},
	},
	{
		name: "create_document",
		label: () => "新建文档",
		description: "新建空白OFD文档并进入编辑态（默认A4 210×297mm）。同一轮已新建文档后勿重复调用，调整版式请直接修改或删改当前文档。",
		parameters: {
			type: "object",
			properties: {
				title: { type: "string" },
				width: { type: "number", description: "宽mm，默认210" },
				height: { type: "number", description: "高mm，默认297" },
			},
		},
		async run(ctx, args) {
			const created = await ctx.createBlankDocument(args.title, args.width, args.height);
			const availableFonts = await ctx.listAvailableFonts(24, true);
			return { detail: `共${created.pageCount || 1}页`, result: { ...created, availableFonts } };
		},
	},
	{
		name: "append_flow_content",
		label: () => "流式排版",
		description: "流式自动排版并分页生成标准OFD内容（标题/多级标题/段落/列表/分隔线/跨页续表/留白/分页/眉脚）。边距与尺寸单位mm，字号fontSize与行距lineHeight单位pt，支持文档与各块分别指定font字体名。",
		parameters: {
			type: "object",
			properties: {
				startPage: { type: "integer", description: "起始页（0或省略为末页）" },
				startY: { type: "number", description: "起始纵坐标mm(0为顶边距)" },
				marginTop: { type: "number" },
				marginBottom: { type: "number" },
				marginLeft: { type: "number" },
				marginRight: { type: "number" },
				font: { type: "string", description: "默认字体名（从可用字体选用，如仿宋/宋体/黑体/楷体）" },
				fontSize: { type: "number", description: "默认字号pt（如三号16/四号14/小四12/五号10.5）" },
				lineHeight: { type: "number", description: "默认行距pt（如28）" },
				color: { type: "string" },
				headerFooter: {
					type: "object",
					description: "可选页眉页脚，文本支持{page}/{total}/{date}/{title}变量",
					properties: {
						font: { type: "string", description: "眉脚字体名" },
						headerLeft: { type: "string" },
						headerCenter: { type: "string" },
						headerRight: { type: "string" },
						footerLeft: { type: "string" },
						footerCenter: { type: "string" },
						footerRight: { type: "string" },
						headerLine: { type: "string", enum: ["none", "solid", "dashed", "double"] },
						footerLine: { type: "string", enum: ["none", "solid", "dashed", "double"] },
					},
				},
				blocks: {
					type: "array",
					items: {
						type: "object",
						properties: {
							type: { type: "string", enum: ["title", "heading", "paragraph", "list", "divider", "table", "spacer", "pageBreak"] },
							text: { type: "string" },
							level: { type: "integer", description: "1-3" },
							items: { type: "array", items: { type: "string" } },
							ordered: { type: "boolean" },
							font: { type: "string", description: "该块字体名（可覆盖默认字体，如方正小标宋简体/黑体/楷体/仿宋/宋体）" },
							fontSize: { type: "number", description: "字号pt（如二号22/三号16/小四12/五号10.5）" },
							bold: { type: "boolean" },
							italic: { type: "boolean" },
							underline: { type: "boolean" },
							color: { type: "string" },
							align: { type: "string", enum: ["left", "center", "right", "justify"] },
							indent: { type: "number", description: "首行缩进mm" },
							lineHeight: { type: "number", description: "行距pt（如28）" },
							lineWidth: { type: "number" },
							height: { type: "number" },
							columns: { type: "array", items: { type: "string" } },
							rows: { type: "array", items: { type: "array", items: { type: "string" } } },
							colWidths: { type: "array", items: { type: "number" } },
							headerBg: { type: "string" },
						},
						required: ["type"],
					},
				},
			},
			required: ["blocks"],
		},
		async run(ctx, args) {
			if (!ctx.getState().doc) await ctx.createBlankDocument("未命名", 210, 297);
			await ctx.ensureEditing();
			const baseFont = await ctx.resolveFont(args.font || "");
			if (!nativeHost && !baseFont.fontID && !baseFont.bytes) throw new Error("请先添加可用字体");
			const extraFonts = [];
			const resolvedMap = new Map();
			const usedNames = new Set();
			const bindFont = async name => {
				const raw = String(name || "").trim();
				if (!raw) return "";
				const cacheKey = normFontKey(raw);
				if (resolvedMap.has(cacheKey)) return resolvedMap.get(cacheKey);
				const f = await ctx.resolveFont(raw);
				let ref = "";
				if (f.fontID) {
					ref = f.fontID;
				} else if (f.bytes) {
					const sameChoice = extraFonts.find(it => it.choiceKey && f.choiceKey && it.choiceKey === f.choiceKey);
					if (sameChoice) {
						ref = sameChoice.key;
					} else {
						ref = `__ai_font_${extraFonts.length + 1}`;
						extraFonts.push({ key: ref, data: f.bytes, choiceKey: f.choiceKey || "" });
					}
				}
				if (f.name) usedNames.add(f.name);
				resolvedMap.set(cacheKey, ref);
				return ref;
			};
			if (baseFont.name) usedNames.add(baseFont.name);
			let docFontRef = baseFont.fontID || "";
			if (!docFontRef && baseFont.bytes && args.font) {
				docFontRef = "__ai_font_0";
				extraFonts.push({ key: docFontRef, data: baseFont.bytes, choiceKey: baseFont.choiceKey || "" });
				resolvedMap.set(normFontKey(args.font), docFontRef);
			}
			const blocks = [];
			for (const rawBlk of Array.isArray(args.blocks) ? args.blocks : []) {
				const blk = { ...rawBlk };
				if (blk.font) blk.font = await bindFont(blk.font);
				if (blk.fontSize) blk.fontSize = ptToMM(blk.fontSize);
				if (blk.lineHeight) blk.lineHeight = ptToMM(blk.lineHeight);
				blocks.push(blk);
			}
			const spec = {
				marginTop: args.marginTop || 0,
				marginBottom: args.marginBottom || 0,
				marginLeft: args.marginLeft || 0,
				marginRight: args.marginRight || 0,
				font: docFontRef,
				fontSize: ptToMM(args.fontSize),
				lineHeight: ptToMM(args.lineHeight),
				color: args.color || "",
				blocks,
			};
			if (args.headerFooter && typeof args.headerFooter === "object") {
				const hf = args.headerFooter;
				const hfFont = hf.font ? await bindFont(hf.font) : "";
				spec.headerFooter = {
					header: {
						font: hfFont,
						normal: { left: hf.headerLeft || "", center: hf.headerCenter || "", right: hf.headerRight || "" },
						line: hf.headerLine && hf.headerLine !== "none" ? { style: hf.headerLine } : undefined,
					},
					footer: {
						font: hfFont,
						normal: { left: hf.footerLeft || "", center: hf.footerCenter || "", right: hf.footerRight || "" },
						line: hf.footerLine && hf.footerLine !== "none" ? { style: hf.footerLine } : undefined,
					},
				};
			}
			const startPage = Number(args.startPage) > 0 ? Number(args.startPage) - 1 : -1;
			const startY = Number(args.startY) > 0 ? Number(args.startY) : 0;
			ctx.getState().lastFlowResult = null;
			const extraPayload = extraFonts.length ? extraFonts.map(({ key, data }) => ({ key, data })) : null;
			const ok = await ctx.changeDocument("ofdgoAppendFlowContent", startPage, startY, JSON.stringify(spec), docFontRef ? null : baseFont.bytes, extraPayload);
			if (!ok) throw new Error("排版写入失败");
			const flow = ctx.getState().lastFlowResult || { startPage: 0, endPage: ctx.getState().pageIndex, addedPages: 0, objectIDs: [] };
			await ctx.navigatePage(flow.endPage);
			return {
				detail: `共${spec.blocks.length}项`,
				result: { startPage: flow.startPage + 1, endPage: flow.endPage + 1, addedPages: flow.addedPages, objects: flow.objectIDs?.length || 0, cursorY: flow.cursorY, fonts: [...usedNames] },
			};
		},
	},
	{
		name: "insert_shape",
		label: () => "插入图形",
		description: "在指定页插入矢量图形（直线/箭头/双箭头/矩形/椭圆）。",
		parameters: {
			type: "object",
			properties: {
				page: { type: "integer", description: "页码，默认当前页" },
				shape: { type: "string", enum: ["line", "arrow", "doubleArrow", "rectangle", "ellipse"] },
				x: { type: "number" },
				y: { type: "number" },
				w: { type: "number" },
				h: { type: "number" },
				fill: { type: "boolean" },
				fillColor: { type: "string" },
				stroke: { type: "boolean" },
				strokeColor: { type: "string" },
				lineWidth: { type: "number" },
			},
			required: ["shape", "x", "y", "w", "h"],
		},
		async run(ctx, args) {
			await ctx.ensureEditing();
			const st = ctx.getState();
			const pageIdx = clampPage(args.page, st.doc?.pageCount, st.pageIndex + 1) - 1;
			const fill = Boolean(args.fill);
			const stroke = args.stroke !== false;
			const ok = await ctx.changeDocument(
				"ofdgoInsertShape", pageIdx, String(args.shape || "rectangle"),
				Number(args.x) || 20, Number(args.y) || 20, Math.max(1, Number(args.w) || 30), Math.max(1, Number(args.h) || 15),
				fill, args.fillColor || "#e2f0ed", stroke, args.strokeColor || "#087f6d", Number(args.lineWidth) || 0.5
			);
			if (!ok) throw new Error("插入图形失败");
			await ctx.navigatePage(pageIdx);
			return { detail: `第${pageIdx + 1}页`, result: { ok: true, page: pageIdx + 1 } };
		},
	},
	{
		name: "add_annotation",
		label: a => a?.kind === "highlight" ? "添加高亮" : "添加批注",
		description: "在指定页毫米坐标添加高亮或批注注解。",
		parameters: {
			type: "object",
			properties: {
				page: { type: "integer" },
				kind: { type: "string", enum: ["highlight", "note"] },
				x: { type: "number" },
				y: { type: "number" },
				w: { type: "number" },
				h: { type: "number" },
				remark: { type: "string" },
				color: { type: "string" },
			},
			required: ["page", "kind", "x", "y", "w", "h"],
		},
		async run(ctx, args) {
			await ctx.ensureEditing();
			const now = ctx.getState();
			const pageIdx = clampPage(args.page, now.doc?.pageCount, 1) - 1;
			const isHighlight = args.kind === "highlight";
			const payload = {
				kind: isHighlight ? "highlight" : "note",
				pages: String(pageIdx + 1),
				x: Number(args.x) || 20,
				y: Number(args.y) || 20,
				width: Math.max(4, Number(args.w) || 30),
				height: Math.max(4, Number(args.h) || 8),
				color: args.color || (isHighlight ? "#fde047" : "#0f766e"),
				alpha: isHighlight ? 110 : 255,
				text: String(args.remark || ""),
				creator: "OFDGo",
			};
			const ok = await ctx.changeDocument("ofdgoWriteAnnotation", pageIdx, JSON.stringify(payload), null, null);
			if (!ok) throw new Error("添加注解失败");
			await ctx.navigatePage(pageIdx);
			return { detail: `第${pageIdx + 1}页`, result: { ok: true, page: pageIdx + 1 } };
		},
	},
	{
		name: "add_watermark",
		label: () => "添加水印",
		description: "在指定页范围添加文字水印（支持平铺、角度、透明度与字号颜色）。",
		parameters: {
			type: "object",
			properties: {
				text: { type: "string", description: "水印文字" },
				font: { type: "string", description: "可选字体名" },
				pages: { type: "string", description: "页码范围如1-3，留空为全部" },
				color: { type: "string", description: "颜色如#88929a" },
				size: { type: "number", description: "字号pt，默认36" },
				alpha: { type: "integer", description: "不透明度10-255，默认50" },
				angle: { type: "number", description: "角度，默认-35" },
				tile: { type: "boolean", description: "是否平铺，默认true" },
				gap: { type: "number", description: "平铺间距mm，默认36" },
			},
			required: ["text"],
		},
		async run(ctx, args) {
			await ctx.ensureEditing();
			const font = await ctx.resolveFont(args.font || "", { needBytes: true });
			if (!font.bytes) throw new Error("请先添加可用字体");
			const text = String(args.text || "").trim();
			if (!text) throw new Error("缺少水印文字");
			const now = ctx.getState();
			const total = now.doc?.pageCount || 1;
			const size = ptToMM(args.size) || ptToMM(36);
			const payload = {
				kind: "watermark",
				pages: String(args.pages || "").trim() || (total > 1 ? `1-${total}` : "1"),
				text,
				color: args.color || "#88929a",
				size,
				alpha: Math.max(10, Math.min(255, Number(args.alpha) || 50)),
				angle: Number.isFinite(args.angle) ? args.angle : -35,
				tile: args.tile !== false,
				gap: Number(args.gap) > 0 ? Number(args.gap) : 36,
				width: Math.max(30, text.length * size * 1.25),
				height: Math.max(10, size * 1.5),
				creator: "OFDGo",
			};
			const ok = await ctx.changeDocument("ofdgoWriteAnnotation", now.pageIndex || 0, JSON.stringify(payload), font.bytes, null);
			if (!ok) throw new Error("添加水印失败");
			return { detail: formatPageScope(args.pages, total), result: { ok: true, text } };
		},
	},
	{
		name: "manage_header_footer",
		label: a => a?.action === "remove" ? "清除眉脚" : "应用眉脚",
		description: "应用或清除托管页眉、页脚、分隔线、自动页码({page}/{total}/{date}/{title}/{bates})。",
		parameters: {
			type: "object",
			properties: {
				action: { type: "string", enum: ["apply", "remove"], description: "默认apply" },
				ruleID: { type: "string", description: "remove时可选指定规则ID，留空清除全部" },
				pages: { type: "string", description: "页码范围如1-5，留空为全部" },
				font: { type: "string", description: "可选眉脚字体名" },
				differentFirst: { type: "boolean" },
				overlap: { type: "string", enum: ["overlay", "shrink", "overwrite"] },
				headerLeft: { type: "string" },
				headerCenter: { type: "string" },
				headerRight: { type: "string" },
				footerLeft: { type: "string" },
				footerCenter: { type: "string" },
				footerRight: { type: "string" },
				headerLine: { type: "string", enum: ["none", "solid", "dashed", "double"] },
				footerLine: { type: "string", enum: ["none", "solid", "dashed", "double"] },
				batesPrefix: { type: "string" },
				batesStart: { type: "integer" },
				batesDigits: { type: "integer" },
			},
		},
		async run(ctx, args) {
			await ctx.ensureEditing();
			if (args.action === "remove") {
				const ok = await ctx.changeDocument("ofdgoHeaderFooterAction", "remove", JSON.stringify({ ruleID: args.ruleID || "" }));
				if (!ok) throw new Error("清除眉脚失败");
				return { detail: "已清除", result: { ok: true } };
			}
			const font = await ctx.resolveFont(args.font || "");
			if (!nativeHost && !font.fontID && !font.bytes) throw new Error("请先添加可用字体");
			const rule = {
				pages: args.pages || "",
				differentFirst: Boolean(args.differentFirst),
				overlap: args.overlap || "overlay",
				header: {
					font: font.fontID,
					normal: { left: args.headerLeft || "", center: args.headerCenter || "", right: args.headerRight || "" },
					line: args.headerLine && args.headerLine !== "none" ? { style: args.headerLine } : undefined,
				},
				footer: {
					font: font.fontID || "__same_as_header__",
					normal: { left: args.footerLeft || "", center: args.footerCenter || "", right: args.footerRight || "" },
					line: args.footerLine && args.footerLine !== "none" ? { style: args.footerLine } : undefined,
				},
				bates: { prefix: args.batesPrefix || "", start: Number(args.batesStart) || 1, digits: Number(args.batesDigits) || 6 },
			};
			const ok = await ctx.changeDocument("ofdgoHeaderFooterAction", "apply", JSON.stringify(rule), font.bytes, null);
			if (!ok) throw new Error("应用眉脚失败");
			const now = ctx.getState();
			return { detail: formatPageScope(args.pages, now.doc?.pageCount || 1), result: { ok: true, rules: now.lastHeaderFooterResult?.rules?.length || 1 } };
		},
	},
	{
		name: "manage_pages",
		label: a => ({ add: "新增页面", copy: "复制页面", delete: "删除页面", rotate: "旋转页面", resize: "调整尺寸", move: "移动页面" }[a?.action] || "管理页面"),
		description: "增删改页面：add(新增空白页)、copy(复制)、delete(删页)、rotate(旋转90/180/270)、resize(改宽高mm)、move(移动到目标页)。",
		parameters: {
			type: "object",
			properties: {
				action: { type: "string", enum: ["add", "copy", "delete", "rotate", "resize", "move"] },
				pages: { type: "string", description: "页码范围如1,3-4（add时可省）" },
				width: { type: "number", description: "add/resize宽mm，默认210" },
				height: { type: "number", description: "add/resize高mm，默认297" },
				angle: { type: "integer", description: "rotate角度(90/180/270/-90)" },
				targetPage: { type: "integer", description: "move目标页码" },
			},
			required: ["action"],
		},
		async run(ctx, args) {
			await ctx.ensureEditing();
			const st = ctx.getState();
			const act = String(args.action || "");
			const curPage = st.pageIndex || 0;
			const curDim = st.doc?.pages?.[curPage] || { width: 210, height: 297 };
			let ok = false;
			if (act === "add") {
				const w = Number(args.width) > 20 ? Number(args.width) : curDim.width;
				const h = Number(args.height) > 20 ? Number(args.height) : curDim.height;
				ok = await ctx.changeDocument("ofdgoChangePage", "add", curPage, w, h);
			} else {
				const range = String(args.pages || `${curPage + 1}`).trim();
				if (act === "copy" || act === "delete") {
					ok = await ctx.changeDocument("ofdgoBatchPages", act, range);
				} else if (act === "rotate") {
					ok = await ctx.changeDocument("ofdgoBatchPages", "rotate", range, Number(args.angle) || 90);
				} else if (act === "resize") {
					ok = await ctx.changeDocument("ofdgoBatchPages", "resize", range, Number(args.width) || 210, Number(args.height) || 297);
				} else if (act === "move") {
					ok = await ctx.changeDocument("ofdgoBatchPages", "move", range, Math.max(0, (Number(args.targetPage) || 1) - 1));
				} else {
					throw new Error("页面操作无效");
				}
			}
			if (!ok) throw new Error("页面操作失败");
			const count = ctx.getState().doc?.pageCount || 0;
			const detail = act === "move" ? `第${clampPage(args.targetPage, count, 1)}页` : `共${count}页`;
			return { detail, result: { ok: true, pageCount: count } };
		},
	},
	{
		name: "manage_outline",
		label: a => ({ add: "新增目录", update: "修改目录", delete: "删除目录" }[a?.action] || "编辑目录"),
		description: "增删改文档目录大纲节点；path为从0开始的索引数组（add时为父路径，空数组表示顶级）。",
		parameters: {
			type: "object",
			properties: {
				action: { type: "string", enum: ["add", "update", "delete"] },
				path: { type: "array", items: { type: "integer" }, description: "从0开始的索引路径，如[]或[0,1]" },
				title: { type: "string" },
				page: { type: "integer", description: "目标页码" },
			},
			required: ["action"],
		},
		async run(ctx, args) {
			await ctx.ensureEditing();
			const act = String(args.action || "");
			const path = Array.isArray(args.path) ? args.path.map(n => Number(n)).filter(Number.isInteger) : [];
			const page = Number(args.page) > 0 ? Number(args.page) - 1 : -1;
			const ok = await ctx.changeDocument("ofdgoChangeOutline", act, path, String(args.title || ""), page);
			if (!ok) throw new Error("目录操作失败");
			const total = serializeOutlines(ctx.getState().doc?.outlines || []).length;
			return { detail: `共${total}项`, result: { ok: true, total } };
		},
	},
	{
		name: "update_document_info",
		label: () => "修改属性",
		description: "修改文档元数据（标题、作者、主题、摘要），省略字段保持原值。",
		parameters: {
			type: "object",
			properties: {
				title: { type: "string" },
				author: { type: "string" },
				subject: { type: "string" },
				abstract: { type: "string" },
			},
		},
		async run(ctx, args) {
			await ctx.ensureEditing();
			const patch = {};
			if (typeof args.title === "string") patch.Title = args.title;
			if (typeof args.author === "string") patch.Author = args.author;
			if (typeof args.subject === "string") patch.Subject = args.subject;
			if (typeof args.abstract === "string") patch.Abstract = args.abstract;
			const ok = await ctx.changeDocument("ofdgoUpdateInfo", JSON.stringify(patch), ctx.getState().doc?.documentIndex || 0);
			if (!ok) throw new Error("修改属性失败");
			const updated = Object.keys(patch);
			return { detail: `共${updated.length}项`, result: { ok: true, updated } };
		},
	},
	{
		name: "replace_text",
		label: () => "替换文本",
		description: "全文或指定页文本/正则替换并自动重排。",
		parameters: {
			type: "object",
			properties: {
				query: { type: "string" },
				replacement: { type: "string" },
				page: { type: "integer", description: "可选页码，省略为全文" },
				regex: { type: "boolean" },
				caseSensitive: { type: "boolean" },
			},
			required: ["query", "replacement"],
		},
		async run(ctx, args) {
			await ctx.ensureEditing();
			const pages = Number(args.page) > 0 ? [Number(args.page) - 1] : [];
			const opts = { regex: Boolean(args.regex), caseSensitive: Boolean(args.caseSensitive), wholeWord: false, crossLine: true, reflow: true };
			const ok = await ctx.changeDocument("ofdgoReplaceText", pages, String(args.query || ""), String(args.replacement ?? ""), opts);
			if (!ok) throw new Error("替换失败");
			const res = ctx.getState().lastReplaceResult || {};
			return { detail: `共${res.replaced || 0}处`, result: res };
		},
	},
	{
		name: "update_object",
		label: () => "修改对象",
		description: "修改指定页对象的文字/字体/字号/颜色，或平移(dx,dy mm)/旋转(angle度)该对象。",
		parameters: {
			type: "object",
			properties: {
				page: { type: "integer" },
				id: { type: "string", description: "对象ID（先由list_page_objects获取）" },
				text: { type: "string", description: "新文字（仅文字对象）" },
				font: { type: "string", description: "新字体名（仅文字对象，从可用字体选用）" },
				fontSize: { type: "number", description: "新字号pt（仅文字对象，如二号22/三号16/五号10.5）" },
				color: { type: "string", description: "新颜色#RRGGBB（仅文字对象）" },
				dx: { type: "number", description: "水平位移mm" },
				dy: { type: "number", description: "垂直位移mm" },
				angle: { type: "number", description: "旋转角度" },
			},
			required: ["page", "id"],
		},
		async run(ctx, args) {
			await ctx.ensureEditing();
			const st = ctx.getState();
			const pageIdx = clampPage(args.page, st.doc?.pageCount, 1) - 1;
			const id = String(args.id || "").trim();
			if (!id) throw new Error("缺少对象ID");
			let changed = false;
			if (args.text !== undefined || args.font !== undefined || args.fontSize !== undefined || args.color !== undefined) {
				let curSize = ptToMM(args.fontSize);
				if (!curSize) {
					const objs = await ctx.callWASM("ofdgoPageObjects", pageIdx, true);
					const found = (objs?.objects || []).find(o => o.id === id);
					if (found?.size) curSize = found.size;
				}
				const font = (args.text !== undefined || args.font !== undefined) ? await ctx.resolveFont(args.font || "", { needBytes: Boolean(args.font) }) : { bytes: null };
				const ok = await ctx.changeDocument(
					"ofdgoUpdateText", pageIdx, id,
					args.text !== undefined ? String(args.text) : null,
					font.bytes || null, curSize || ptToMM(10.5), args.color || null, true
				);
				if (!ok) throw new Error("修改文字失败");
				changed = true;
			}
			if (Number(args.dx) || Number(args.dy)) {
				const ok = await ctx.changeDocument("ofdgoTransformObject", pageIdx, id, Number(args.dx) || 0, Number(args.dy) || 0, 1);
				if (!ok) throw new Error("平移对象失败");
				changed = true;
			}
			if (Number(args.angle)) {
				const ok = await ctx.changeDocument("ofdgoRotateObjects", pageIdx, [id], Number(args.angle));
				if (!ok) throw new Error("旋转对象失败");
				changed = true;
			}
			if (!changed) throw new Error("未提供修改参数");
			await ctx.navigatePage(pageIdx);
			return { detail: `第${pageIdx + 1}页`, result: { ok: true, page: pageIdx + 1, id } };
		},
	},
	{
		name: "delete_objects",
		label: () => "删除对象",
		description: "按对象ID批量删除指定页上的对象。",
		parameters: {
			type: "object",
			properties: {
				page: { type: "integer" },
				ids: { type: "array", items: { type: "string" } },
			},
			required: ["page", "ids"],
		},
		async run(ctx, args) {
			await ctx.ensureEditing();
			const st = ctx.getState();
			const pageIdx = clampPage(args.page, st.doc?.pageCount, 1) - 1;
			const ids = (Array.isArray(args.ids) ? args.ids : []).map(v => String(v || "").trim()).filter(Boolean);
			if (!ids.length) throw new Error("缺少对象ID");
			const ok = await ctx.changeDocument("ofdgoDeleteObjects", pageIdx, ids);
			if (!ok) throw new Error("删除对象失败");
			return { detail: `共${ids.length}项`, result: { ok: true, deleted: ids.length } };
		},
	},
	{
		name: "redact_by_pattern",
		label: () => "密文脱敏",
		description: "按关键词或正则对全文执行密文涂黑脱敏（未保存前可撤销）。",
		parameters: {
			type: "object",
			properties: {
				query: { type: "string", description: "敏感词或正则" },
				regex: { type: "boolean" },
			},
			required: ["query"],
		},
		async run(ctx, args) {
			await ctx.ensureEditing();
			const opts = { regex: Boolean(args.regex), caseSensitive: false, wholeWord: false, crossLine: true };
			const ok = await ctx.changeDocument("ofdgoRedactSearch", [], String(args.query || ""), opts, JSON.stringify({ fillColor: "#000000", overlayText: "" }), null);
			if (!ok) throw new Error("脱敏失败");
			const report = ctx.getState().lastRedactReport || {};
			const count = (report.removedText || 0) + (report.maskedImages || 0) + (report.maskedPaths || 0) + (report.removedAnnotations || 0) || (Array.isArray(report.pages) ? report.pages.length : 0);
			return { detail: `共${count}处`, result: report };
		},
	},
];

const TOOL_MAP = new Map(AI_TOOLS.map(t => [t.name, t]));

function getActiveToolSchemas(visionEnabled) {
	return AI_TOOLS
		.filter(t => !t.visionOnly || visionEnabled)
		.map(({ name, description, parameters }) => ({ name, description, parameters }));
}

function formatToolLabel(name, args) {
	const tool = TOOL_MAP.get(name);
	return tool ? tool.label(args) : name;
}

function cleanEndpoint(endpoint) {
	return String(endpoint || "").trim().replace(/\/+$/, "");
}

function endpointHost(endpoint) {
	try { return new URL(String(endpoint || "").trim()).host.toLowerCase(); } catch { return ""; }
}

function uniqueProfileName(baseName, profiles) {
	const used = new Set((profiles || []).map(p => p.name));
	if (!used.has(baseName)) return baseName;
	let n = 2;
	while (used.has(`${baseName} ${n}`)) n++;
	return `${baseName} ${n}`;
}

function sameIntelligenceConfig(a, b) {
	if (a.enabled !== b.enabled || a.current !== b.current || a.profiles.length !== b.profiles.length) return false;
	for (let i = 0; i < a.profiles.length; i++) {
		const x = a.profiles[i], y = b.profiles[i];
		if (x.name !== y.name || x.protocol !== y.protocol || x.endpoint !== y.endpoint || x.key !== y.key || x.model !== y.model) return false;
	}
	return true;
}

function getActiveProfile(cfg) {
	if (!cfg?.profiles?.length) return null;
	return cfg.profiles.find(p => p.name === cfg.current) || cfg.profiles[0];
}

function loadCachedModels() {
	const map = new Map();
	try {
		const raw = localStorage.getItem(MODELS_KEY);
		if (raw) {
			const parsed = JSON.parse(raw);
			if (parsed && typeof parsed === "object") {
				for (const [name, list] of Object.entries(parsed)) {
					if (Array.isArray(list)) map.set(name, list.filter(v => typeof v === "string" && v));
				}
			}
		}
	} catch {}
	return map;
}

function saveCachedModels(map, validNames) {
	try {
		const out = {};
		const allow = validNames ? new Set(validNames) : null;
		for (const [name, list] of map.entries()) {
			if (allow && !allow.has(name)) continue;
			if (Array.isArray(list) && list.length) out[name] = list;
		}
		localStorage.setItem(MODELS_KEY, JSON.stringify(out));
	} catch {}
}

async function saveIntelligenceConfig(cfg) {
	const normalized = window.ofdgoConfig.normalizeIntelligence(cfg);
	if (nativeHost) {
		return window.ofdgoConfig.normalizeIntelligence(await nativeHost.call("intelligence", {
			enabled: normalized.enabled,
			current: normalized.current,
			profiles: normalized.profiles,
		}));
	}
	return window.ofdgoConfig.write({ intelligence: normalized }).intelligence;
}

function parseAPIError(text, status) {
	const raw = String(text || "").trim();
	if (!raw) return status ? `请求失败 (HTTP ${status})` : "请求失败";
	try {
		const data = JSON.parse(raw);
		const msg = data?.error?.message || data?.message || data?.error;
		if (typeof msg === "string" && msg.trim()) return status ? `HTTP ${status}：${msg.trim()}` : msg.trim();
	} catch {}
	const compact = raw.replace(/<[^>]+>/g, " ").replace(/\s+/g, " ").trim();
	const clipped = compact.length > 180 ? `${compact.slice(0, 180)}...` : compact;
	return status ? `HTTP ${status}：${clipped}` : clipped;
}

function isContextOverflowError(err) {
	const msg = String(err?.message || err || "");
	return /context[_ -]?length|maximum context|too many tokens|token limit|exceeds.*(context|limit|window)|prompt is too long|input is too long|request too large|http 413/i.test(msg);
}

function isVisionUnsupportedError(err) {
	const msg = String(err?.message || err || "");
	return /(image|vision|multimodal|media|input_image)/i.test(msg) && /(not support|unsupported|does not support|cannot|invalid|unknown|only text|not allow|not accept|bad request|unrecognized)/i.test(msg);
}

function estimateTokens(text) {
	const s = String(text || "");
	let n = 0;
	for (let i = 0; i < s.length; i++) n += s.charCodeAt(i) > 127 ? 0.65 : 0.28;
	return n;
}

function validateProfile(profile, needModel = false) {
	const ep = cleanEndpoint(profile.endpoint);
	const key = String(profile.key || "").trim();
	const model = String(profile.model || "").trim();
	if (!ep) throw new Error("请填地址");
	if (needModel && !model) throw new Error("请选模型");
	if (profile.protocol === "gemini" && !key) throw new Error("请填密钥");
	return { ep, key, model };
}

function buildProtocolHeaders(protocol, key, withJSON = false) {
	const headers = {};
	if (withJSON) headers["Content-Type"] = "application/json";
	if (protocol === "gemini") {
		if (key) headers["x-goog-api-key"] = key;
	} else if (protocol === "anthropic") {
		headers["anthropic-version"] = "2023-06-01";
		if (key) headers["x-api-key"] = key;
	} else if (key) {
		headers.Authorization = `Bearer ${key}`;
	}
	return headers;
}

function createSSEParser(onEvent) {
	let eventName = "";
	let dataLines = [];
	const flush = () => {
		if (!dataLines.length) {
			eventName = "";
			return;
		}
		const payload = dataLines.join("\n");
		const ev = eventName;
		eventName = "";
		dataLines = [];
		onEvent(ev, payload);
	};
	return {
		push(line) {
			if (line === "") {
				flush();
				return;
			}
			if (line.startsWith(":")) return;
			if (line.startsWith("event:")) {
				eventName = line.slice(6).trim();
				return;
			}
			if (line.startsWith("data:")) {
				const value = line.slice(5);
				dataLines.push(value.startsWith(" ") ? value.slice(1) : value);
			}
		},
		end() {
			flush();
		},
	};
}

async function runSSEStream(req, onJSON, signal) {
	const parser = createSSEParser((ev, payload) => {
		if (payload === "[DONE]") return;
		let obj;
		try { obj = JSON.parse(payload); } catch { return; }
		onJSON(ev, obj);
	});
	await aiStream(req, line => parser.push(line), signal);
	parser.end();
}

function collectOpenAIFunctionCall(item, toolCalls) {
	if (item?.type !== "function_call") return;
	let parsedArgs = {};
	if (typeof item.arguments === "string" && item.arguments.trim()) {
		try { parsedArgs = JSON.parse(item.arguments); } catch {}
	}
	toolCalls.push({ id: item.call_id || item.id, name: item.name, args: parsedArgs });
}

async function fetchAIModels(protocol, profile, signal) {
	const { ep, key } = validateProfile({ ...profile, protocol }, false);
	if (protocol === "gemini") {
		const resp = await aiFetch({
			url: `${ep}/models?pageSize=100`,
			method: "GET",
			headers: buildProtocolHeaders(protocol, key, false),
		}, signal);
		if (!resp.ok) throw new Error(parseAPIError(resp.body, resp.status));
		const data = JSON.parse(resp.body || "{}");
		const list = Array.isArray(data.models) ? data.models : [];
		return list
			.filter(m => Array.isArray(m.supportedGenerationMethods) && m.supportedGenerationMethods.includes("generateContent"))
			.map(m => String(m.name || "").replace(/^models\//, ""))
			.filter(name => name && !/(embedding|imagen|veo|aqa|tts)/i.test(name));
	}
	let resp = await aiFetch({
		url: `${ep}/models`,
		method: "GET",
		headers: buildProtocolHeaders(protocol, key, false),
	}, signal);
	if (!resp.ok && protocol === "anthropic" && ep.includes("/anthropic/")) {
		const fallback = ep.replace(/\/anthropic\/v1$/i, "/v1").replace(/\/anthropic$/i, "/v1");
		resp = await aiFetch({
			url: `${fallback}/models`,
			method: "GET",
			headers: buildProtocolHeaders("openai", key, false),
		}, signal);
	}
	if (!resp.ok) throw new Error(parseAPIError(resp.body, resp.status));
	const data = JSON.parse(resp.body || "{}");
	const items = Array.isArray(data.data) ? data.data : [];
	return items.map(m => String(m.id || "")).filter(Boolean);
}

async function testAIConnection(protocol, profile, signal) {
	const { ep, key, model } = validateProfile({ ...profile, protocol }, true);
	const started = performance.now();
	const headers = buildProtocolHeaders(protocol, key, true);
	let url, body;
	if (protocol === "gemini") {
		url = `${ep}/interactions`;
		body = { model, input: AI_PROMPTS.testPing };
	} else if (protocol === "anthropic") {
		url = `${ep}/messages`;
		body = { model, max_tokens: 16, messages: [{ role: "user", content: AI_PROMPTS.testPing }] };
	} else {
		url = `${ep}/responses`;
		body = { model, input: AI_PROMPTS.testPing, max_output_tokens: 16 };
	}
	const resp = await aiFetch({ url, method: "POST", headers, body: JSON.stringify(body) }, signal);
	if (!resp.ok) throw new Error(parseAPIError(resp.body, resp.status));
	return Math.max(1, Math.round(performance.now() - started));
}

async function completeSimpleText(protocol, profile, prompt, signal) {
	const ep = cleanEndpoint(profile.endpoint);
	const key = String(profile.key || "").trim();
	const model = String(profile.model || "").trim();
	if (!ep || !model || (protocol === "gemini" && !key)) return "";
	const headers = buildProtocolHeaders(protocol, key, true);
	let resp;
	if (protocol === "gemini") {
		resp = await aiFetch({ url: `${ep}/interactions`, method: "POST", headers, body: JSON.stringify({ model, input: prompt }) }, signal);
		if (!resp.ok) return "";
		const data = JSON.parse(resp.body || "{}");
		const outputs = Array.isArray(data?.outputs) ? data.outputs : [];
		return outputs.map(o => o?.text || (Array.isArray(o?.content) ? o.content.map(c => c?.text || "").join("") : "")).join("\n").trim();
	}
	if (protocol === "anthropic") {
		resp = await aiFetch({ url: `${ep}/messages`, method: "POST", headers, body: JSON.stringify({ model, max_tokens: 1800, messages: [{ role: "user", content: prompt }] }) }, signal);
		if (!resp.ok) return "";
		const data = JSON.parse(resp.body || "{}");
		const blocks = Array.isArray(data?.content) ? data.content : [];
		return blocks.filter(b => b?.type === "text" && b.text).map(b => b.text).join("\n").trim();
	}
	resp = await aiFetch({ url: `${ep}/responses`, method: "POST", headers, body: JSON.stringify({ model, input: prompt, store: false, max_output_tokens: 1800 }) }, signal);
	if (!resp.ok) return "";
	const data = JSON.parse(resp.body || "{}");
	if (typeof data?.output_text === "string" && data.output_text.trim()) return data.output_text.trim();
	const items = Array.isArray(data?.output) ? data.output : [];
	return items.flatMap(it => Array.isArray(it?.content) ? it.content : []).filter(c => c?.text).map(c => c.text).join("\n").trim();
}

async function streamTurnGemini(profile, systemPrompt, tools, session, inputPayload, onDelta, signal) {
	const { ep, key, model } = validateProfile(profile, true);
	const body = {
		model,
		stream: true,
		tools: tools.map(t => ({ type: "function", name: t.name, description: t.description, parameters: t.parameters })),
		input: inputPayload,
	};
	if (session.geminiInteractionId) body.previous_interaction_id = session.geminiInteractionId;
	else body.system_instruction = systemPrompt;
	let text = "";
	let thinking = "";
	let outputTokens = 0;
	let interactionId = session.geminiInteractionId || "";
	const steps = new Map();
	const toolCalls = [];
	await runSSEStream({
		url: `${ep}/interactions?alt=sse`,
		method: "POST",
		headers: buildProtocolHeaders("gemini", key, true),
		body: JSON.stringify(body),
	}, (ev, obj) => {
		const type = obj.event_type || ev;
		if (type === "error") throw new Error(obj.error?.message || obj.message || "模型返回错误");
		if (obj.interaction?.id) interactionId = obj.interaction.id;
		const u = obj.interaction?.usage;
		if (u && typeof u === "object") {
			const outTok = (Number(u.total_output_tokens) || 0) + (Number(u.total_thought_tokens) || 0);
			if (outTok > 0) outputTokens = outTok;
			else if ((Number(u.total_tokens) || 0) > (Number(u.total_input_tokens) || 0)) {
				outputTokens = Number(u.total_tokens) - Number(u.total_input_tokens);
			}
		}
		if (type === "step.start" && obj.step) {
			const k = obj.index ?? obj.step_id ?? obj.step.id;
			steps.set(k, {
				type: obj.step.type,
				name: obj.step.name || "",
				callId: obj.step.call_id || obj.step.id || String(k),
				argsText: "",
				argsObj: obj.step.arguments && typeof obj.step.arguments === "object" ? obj.step.arguments : null,
			});
			return;
		}
		if (type === "step.delta" && obj.delta) {
			const step = steps.get(obj.index ?? obj.step_id);
			const d = obj.delta;
			if (d.type === "text" && typeof d.text === "string") {
				if (step?.type === "thought") {
					thinking += d.text;
					onDelta({ type: "thinking", text: d.text });
				} else {
					text += d.text;
					onDelta({ type: "text", text: d.text });
				}
			} else if (d.type === "arguments_delta" && step && typeof d.arguments === "string") {
				step.argsText += d.arguments;
				onDelta({ type: "tool", text: d.arguments });
			}
			return;
		}
		if (type === "step.stop") {
			const step = steps.get(obj.index ?? obj.step_id);
			if (step?.type === "function_call") {
				let parsedArgs = step.argsObj && Object.keys(step.argsObj).length ? step.argsObj : {};
				if (step.argsText.trim()) {
					try { parsedArgs = JSON.parse(step.argsText); } catch {}
				}
				toolCalls.push({ id: step.callId, name: step.name, args: parsedArgs });
			}
		}
	}, signal);
	if (interactionId) session.geminiInteractionId = interactionId;
	session.estimatedChars += estimatePayloadChars(inputPayload) + text.length + thinking.length + JSON.stringify(toolCalls).length;
	return { text, thinking, toolCalls, outputTokens };
}

async function streamTurnOpenAI(profile, systemPrompt, tools, session, onDelta, signal) {
	const { ep, key, model } = validateProfile(profile, true);
	const body = {
		model,
		stream: true,
		store: false,
		instructions: systemPrompt,
		tools: tools.map(t => ({ type: "function", name: t.name, description: t.description, parameters: t.parameters })),
		input: session.openaiInput,
	};
	let text = "";
	let thinking = "";
	let outputTokens = 0;
	const completedItems = [];
	const toolCalls = [];
	await runSSEStream({
		url: `${ep}/responses`,
		method: "POST",
		headers: buildProtocolHeaders("openai", key, true),
		body: JSON.stringify(body),
	}, (ev, obj) => {
		const type = obj.type || ev;
		if (type === "error" || type === "response.failed") {
			throw new Error(obj.error?.message || obj.response?.error?.message || obj.message || "模型请求失败");
		}
		if (type === "response.output_text.delta" && typeof obj.delta === "string") {
			text += obj.delta;
			onDelta({ type: "text", text: obj.delta });
		} else if ((type === "response.reasoning_text.delta" || type === "response.reasoning_summary_text.delta") && typeof obj.delta === "string") {
			thinking += obj.delta;
			onDelta({ type: "thinking", text: obj.delta });
		} else if (type === "response.function_call_arguments.delta" && typeof obj.delta === "string") {
			onDelta({ type: "tool", text: obj.delta });
		} else if (type === "response.output_item.done" && obj.item) {
			completedItems.push(obj.item);
			collectOpenAIFunctionCall(obj.item, toolCalls);
		} else if (type === "response.completed") {
			const outTok = Number(obj.response?.usage?.output_tokens) || 0;
			if (outTok > 0) outputTokens = outTok;
			if (Array.isArray(obj.response?.output) && !completedItems.length) {
				for (const item of obj.response.output) {
					completedItems.push(item);
					collectOpenAIFunctionCall(item, toolCalls);
				}
			}
		}
	}, signal);
	for (const item of completedItems) session.openaiInput.push(item);
	return { text, thinking, toolCalls, outputTokens };
}

async function streamTurnAnthropic(profile, systemPrompt, tools, session, onDelta, signal) {
	const { ep, key, model } = validateProfile(profile, true);
	const body = {
		model,
		max_tokens: 4096,
		stream: true,
		system: systemPrompt,
		tools: tools.map(t => ({ name: t.name, description: t.description, input_schema: t.parameters })),
		messages: session.anthropicMessages,
	};
	let text = "";
	let thinking = "";
	let outputTokens = 0;
	const blocks = new Map();
	const toolCalls = [];
	await runSSEStream({
		url: `${ep}/messages`,
		method: "POST",
		headers: buildProtocolHeaders("anthropic", key, true),
		body: JSON.stringify(body),
	}, (ev, obj) => {
		const type = obj.type || ev;
		if (type === "error") throw new Error(obj.error?.message || obj.message || "模型返回错误");
		if (type === "message_delta") {
			const outTok = Number(obj.usage?.output_tokens) || 0;
			if (outTok > 0) outputTokens = outTok;
			return;
		}
		if (type === "content_block_start" && obj.content_block) {
			const b = obj.content_block;
			if (b.type === "thinking") blocks.set(obj.index, { type: "thinking", thinking: b.thinking || "", signature: b.signature || "" });
			else if (b.type === "text") blocks.set(obj.index, { type: "text", text: b.text || "" });
			else if (b.type === "tool_use") blocks.set(obj.index, { type: "tool_use", id: b.id, name: b.name, inputText: "" });
			return;
		}
		if (type === "content_block_delta" && obj.delta) {
			const block = blocks.get(obj.index);
			const d = obj.delta;
			if (!block) return;
			if (d.type === "text_delta" && typeof d.text === "string") {
				block.text += d.text;
				text += d.text;
				onDelta({ type: "text", text: d.text });
			} else if (d.type === "thinking_delta" && typeof d.thinking === "string") {
				block.thinking += d.thinking;
				thinking += d.thinking;
				onDelta({ type: "thinking", text: d.thinking });
			} else if (d.type === "signature_delta" && typeof d.signature === "string") {
				block.signature += d.signature;
			} else if (d.type === "input_json_delta" && typeof d.partial_json === "string") {
				block.inputText += d.partial_json;
				onDelta({ type: "tool", text: d.partial_json });
			}
		}
	}, signal);
	const assistantContent = [];
	for (const idx of [...blocks.keys()].sort((a, b) => a - b)) {
		const b = blocks.get(idx);
		if (b.type === "thinking") {
			const item = { type: "thinking", thinking: b.thinking };
			if (b.signature) item.signature = b.signature;
			assistantContent.push(item);
		} else if (b.type === "text") {
			if (b.text) assistantContent.push({ type: "text", text: b.text });
		} else if (b.type === "tool_use") {
			let parsedInput = {};
			if (b.inputText.trim()) {
				try { parsedInput = JSON.parse(b.inputText); } catch {}
			}
			assistantContent.push({ type: "tool_use", id: b.id, name: b.name, input: parsedInput });
			toolCalls.push({ id: b.id, name: b.name, args: parsedInput });
		}
	}
	if (assistantContent.length) {
		session.anthropicMessages.push({ role: "assistant", content: assistantContent });
	}
	return { text, thinking, toolCalls, outputTokens };
}

function findUserTurnIndices(list) {
	const starts = [];
	for (let i = 0; i < list.length; i++) {
		if (list[i]?.role === "user" && typeof list[i].content === "string") starts.push(i);
	}
	return starts;
}

function pruneSession(session) {
	const oa = session.openaiInput;
	const oaUserIdx = findUserTurnIndices(oa);
	const oaImageCutoff = oaUserIdx.length > 1 ? oaUserIdx[oaUserIdx.length - 1] : 0;
	const oaToolCutoff = oaUserIdx.length > KEEP_RECENT_TURNS ? oaUserIdx[oaUserIdx.length - KEEP_RECENT_TURNS] : 0;
	const oaCurImages = [];
	for (let i = 0; i < oa.length; i++) {
		const item = oa[i];
		if (!item) continue;
		if (item.role === "user" && Array.isArray(item.content) && item.content.some(p => p?.type === "input_image")) {
			if (i < oaImageCutoff) {
				item.content = item.content.map(p => p?.type === "input_image" ? { type: "input_text", text: AI_PROMPTS.omittedImage } : p);
			} else {
				oaCurImages.push(item);
			}
		}
		if (i < oaToolCutoff && item.type === "function_call_output" && typeof item.output === "string" && item.output.length > TOOL_FOLD_CHAR_LIMIT) {
			item.output = AI_PROMPTS.foldLongText(item.output);
		}
	}
	for (let i = 0; i < oaCurImages.length - MAX_IN_TURN_IMAGES; i++) {
		oaCurImages[i].content = oaCurImages[i].content.map(p => p?.type === "input_image" ? { type: "input_text", text: AI_PROMPTS.omittedImage } : p);
	}
	const an = session.anthropicMessages;
	const anUserIdx = findUserTurnIndices(an);
	const anImageCutoff = anUserIdx.length > 1 ? anUserIdx[anUserIdx.length - 1] : 0;
	const anToolCutoff = anUserIdx.length > KEEP_RECENT_TURNS ? anUserIdx[anUserIdx.length - KEEP_RECENT_TURNS] : 0;
	const anCurImageBlocks = [];
	for (let i = 0; i < an.length; i++) {
		const msg = an[i];
		if (!msg || !Array.isArray(msg.content)) continue;
		for (const block of msg.content) {
			if (!block || block.type !== "tool_result" || !Array.isArray(block.content)) continue;
			if (block.content.some(p => p?.type === "image")) {
				if (i < anImageCutoff) {
					block.content = block.content.map(p => p?.type === "image" ? { type: "text", text: AI_PROMPTS.omittedImage } : p);
				} else {
					anCurImageBlocks.push(block);
				}
			}
			if (i < anToolCutoff && block.content.some(p => p?.type === "text" && p.text.length > TOOL_FOLD_CHAR_LIMIT)) {
				block.content = block.content.map(p => p?.type === "text" ? { type: "text", text: AI_PROMPTS.foldLongText(p.text) } : p);
			}
		}
	}
	for (let i = 0; i < anCurImageBlocks.length - MAX_IN_TURN_IMAGES; i++) {
		anCurImageBlocks[i].content = anCurImageBlocks[i].content.map(p => p?.type === "image" ? { type: "text", text: AI_PROMPTS.omittedImage } : p);
	}
}

function estimatePayloadChars(payload) {
	if (typeof payload === "string") return payload.length;
	if (!Array.isArray(payload)) {
		try { return JSON.stringify(payload).length; } catch { return 0; }
	}
	let total = 0;
	for (const item of payload) {
		if (!item || typeof item !== "object") continue;
		if (item.type === "function_result" && Array.isArray(item.result)) {
			for (const part of item.result) {
				if (part?.type === "image") total += 1200;
				else if (typeof part?.text === "string") total += part.text.length;
			}
		} else if (item.role === "user" && Array.isArray(item.content)) {
			for (const part of item.content) {
				if (part?.type === "input_image" || part?.type === "image") total += 1200;
				else if (part?.type === "tool_result" && Array.isArray(part.content)) {
					for (const sub of part.content) {
						if (sub?.type === "image") total += 1200;
						else if (typeof sub?.text === "string") total += sub.text.length;
					}
				} else if (typeof part?.text === "string") total += part.text.length;
				else { try { total += JSON.stringify(part).length; } catch {} }
			}
		} else if (typeof item.output === "string") {
			total += item.output.length + 32;
		} else if (typeof item.content === "string") {
			total += item.content.length + 16;
		} else {
			try { total += JSON.stringify(item).length; } catch {}
		}
	}
	return total;
}

function estimateSessionChars(session, protocol) {
	if (protocol === "openai") return estimatePayloadChars(session.openaiInput) + session.summary.length;
	if (protocol === "anthropic") return estimatePayloadChars(session.anthropicMessages) + session.summary.length;
	return session.estimatedChars + session.summary.length;
}

async function compactSession(session, protocol, profile, signal, keepTurns = KEEP_RECENT_TURNS, activeTurn = null) {
	const records = activeTurn ? [...session.transcript, activeTurn] : session.transcript;
	const transcriptText = records.map(rec => {
		const steps = rec.steps?.length ? ` [执行：${rec.steps.join("、")}]` : "";
		return `用户：${String(rec.user || "").slice(0, 800)}${steps}\n智能体：${String(rec.reply || "").slice(0, 1000)}`;
	}).join("\n---\n").slice(-36000);
	const prompt = AI_PROMPTS.buildCompactPrompt(session.summary, transcriptText);
	let nextSummary = "";
	try {
		nextSummary = await completeSimpleText(protocol, profile, prompt, signal);
	} catch {}
	const fallbackRecords = activeTurn ? [...session.transcript.slice(-11), activeTurn] : session.transcript.slice(-12);
	session.summary = (nextSummary || AI_PROMPTS.buildFallbackSummary(session.summary, fallbackRecords)).slice(0, 4500);
	session.geminiInteractionId = "";
	session.estimatedChars = session.summary.length;
	if (keepTurns <= 0) {
		session.openaiInput = [];
		session.anthropicMessages = [];
	} else {
		const trimByUserTurns = list => {
			const starts = findUserTurnIndices(list);
			return starts.length <= keepTurns ? list : list.slice(starts[starts.length - keepTurns]);
		};
		session.openaiInput = trimByUserTurns(session.openaiInput);
		session.anthropicMessages = trimByUserTurns(session.anthropicMessages);
	}
	session.transcript = session.transcript.slice(-Math.max(1, keepTurns));
}

function stripSessionImages(session, geminiInput) {
	const note = AI_PROMPTS.unsupportedVision;
	for (const item of session.openaiInput) {
		if (item?.role === "user" && Array.isArray(item.content)) {
			item.content = item.content.map(part => part?.type === "input_image" ? { type: "input_text", text: note } : part);
		}
	}
	for (const msg of session.anthropicMessages) {
		if (!Array.isArray(msg?.content)) continue;
		for (const block of msg.content) {
			if (block?.type === "tool_result" && Array.isArray(block.content)) {
				block.content = block.content.map(part => part?.type === "image" ? { type: "text", text: note } : part);
			}
		}
	}
	if (Array.isArray(geminiInput)) {
		return geminiInput.map(item => {
			if (item?.type === "function_result" && Array.isArray(item.result)) {
				return { ...item, result: item.result.map(part => part?.type === "image" ? { type: "text", text: note } : part) };
			}
			return item;
		});
	}
	return geminiInput;
}

function appendInlineMarkdown(parent, text) {
	const pattern = /(\*\*([^*\n]+)\*\*|`([^`\n]+)`)/g;
	let last = 0;
	for (const match of text.matchAll(pattern)) {
		if (match.index > last) parent.append(text.slice(last, match.index));
		if (match[2] !== undefined) {
			const el = document.createElement("strong");
			el.textContent = match[2];
			parent.append(el);
		} else {
			const el = document.createElement("code");
			el.textContent = match[3];
			parent.append(el);
		}
		last = match.index + match[0].length;
	}
	if (last < text.length) parent.append(text.slice(last));
}

function splitMarkdownBlocks(raw) {
	const text = String(raw || "").replace(/\r\n/g, "\n");
	if (!text.trim()) return [];
	const lines = text.split("\n");
	const blocks = [];
	const splitCells = row => row.trim().replace(/^\|/, "").replace(/\|$/, "").split("|").map(c => c.trim());
	const isTableDivider = row => /^\|?(\s*:?-{3,}:?\s*\|)+\s*:?-{3,}:?\s*\|?$/.test(row.trim());
	let i = 0;
	while (i < lines.length) {
		const trimmed = lines[i].trim();
		if (!trimmed) {
			i++;
			continue;
		}
		if (trimmed.startsWith("```")) {
			const codeLines = [];
			i++;
			while (i < lines.length && !lines[i].trim().startsWith("```")) {
				codeLines.push(lines[i]);
				i++;
			}
			if (i < lines.length) i++;
			const content = codeLines.join("\n");
			blocks.push({ key: `pre:${content}`, type: "pre", content });
			continue;
		}
		if (/^[-*_]{3,}$/.test(trimmed)) {
			blocks.push({ key: "hr", type: "hr" });
			i++;
			continue;
		}
		if (trimmed.includes("|") && i + 1 < lines.length && isTableDivider(lines[i + 1])) {
			const headers = splitCells(trimmed);
			const rows = [];
			const rawLines = [lines[i], lines[i + 1]];
			i += 2;
			while (i < lines.length && lines[i].trim().includes("|")) {
				rawLines.push(lines[i]);
				rows.push(splitCells(lines[i]));
				i++;
			}
			blocks.push({ key: `table:${rawLines.join("\n")}`, type: "table", headers, rows });
			continue;
		}
		const heading = trimmed.match(/^#{1,4}\s+(.+)$/);
		if (heading) {
			blocks.push({ key: `h4:${heading[1]}`, type: "h4", text: heading[1] });
			i++;
			continue;
		}
		const ul = trimmed.match(/^[-*•]\s+(.+)$/);
		const ol = !ul ? trimmed.match(/^\d+[.)、]\s*(.+)$/) : null;
		if (ul || ol) {
			const tag = ul ? "ul" : "ol";
			const items = [];
			while (i < lines.length) {
				const t = lines[i].trim();
				const m = tag === "ul" ? t.match(/^[-*•]\s+(.+)$/) : t.match(/^\d+[.)、]\s*(.+)$/);
				if (!m) break;
				items.push(m[1]);
				i++;
			}
			blocks.push({ key: `${tag}:${items.join("\n")}`, type: tag, items });
			continue;
		}
		const paraLines = [];
		while (i < lines.length) {
			const t = lines[i].trim();
			if (!t || t.startsWith("```") || /^[-*_]{3,}$/.test(t) || /^#{1,4}\s+/.test(t) || /^[-*•]\s+/.test(t) || /^\d+[.)、]\s*/.test(t) || (t.includes("|") && i + 1 < lines.length && isTableDivider(lines[i + 1]))) break;
			paraLines.push(lines[i]);
			i++;
		}
		if (paraLines.length) {
			blocks.push({ key: `p:${paraLines.join("\n")}`, type: "p", lines: paraLines });
		} else {
			blocks.push({ key: `p:${lines[i]}`, type: "p", lines: [lines[i]] });
			i++;
		}
	}
	return blocks;
}

function buildMarkdownBlockNode(blk) {
	if (blk.type === "pre") {
		const pre = document.createElement("pre");
		const code = document.createElement("code");
		code.textContent = blk.content;
		pre.append(code);
		return pre;
	}
	if (blk.type === "hr") return document.createElement("hr");
	if (blk.type === "h4") {
		const h = document.createElement("h4");
		appendInlineMarkdown(h, blk.text);
		return h;
	}
	if (blk.type === "ul" || blk.type === "ol") {
		const list = document.createElement(blk.type);
		for (const item of blk.items) {
			const li = document.createElement("li");
			appendInlineMarkdown(li, item);
			list.append(li);
		}
		return list;
	}
	if (blk.type === "table") {
		const table = document.createElement("table");
		const thead = document.createElement("thead");
		const headRow = document.createElement("tr");
		for (const cell of blk.headers) {
			const th = document.createElement("th");
			appendInlineMarkdown(th, cell);
			headRow.append(th);
		}
		thead.append(headRow);
		table.append(thead);
		const tbody = document.createElement("tbody");
		for (const row of blk.rows) {
			const tr = document.createElement("tr");
			for (let c = 0; c < blk.headers.length; c++) {
				const td = document.createElement("td");
				appendInlineMarkdown(td, row[c] || "");
				tr.append(td);
			}
			tbody.append(tr);
		}
		table.append(tbody);
		return table;
	}
	const p = document.createElement("p");
	blk.lines.forEach((line, idx) => {
		if (idx > 0) p.append(document.createElement("br"));
		appendInlineMarkdown(p, line);
	});
	return p;
}

function createMarkdownStreamRenderer(container) {
	let prevKeys = [];
	return {
		update(raw) {
			const blocks = splitMarkdownBlocks(raw);
			if (!blocks.length) {
				if (prevKeys.length) {
					container.replaceChildren();
					prevKeys = [];
				}
				return;
			}
			let prefix = 0;
			while (prefix < prevKeys.length && prefix < blocks.length && prevKeys[prefix] === blocks[prefix].key) prefix++;
			while (container.childNodes.length > prefix) container.lastChild.remove();
			for (let i = prefix; i < blocks.length; i++) {
				container.append(buildMarkdownBlockNode(blocks[i]));
			}
			prevKeys = blocks.map(b => b.key);
		},
	};
}

class AssistantController {
	constructor(options) {
		this.options = options;
		this.config = window.ofdgoConfig.defaultIntelligence();
		this.activeTab = "info";
		this.running = false;
		this.autoScroll = true;
		this.abortController = null;
		this.session = this.newSession();
		this.cachedModels = loadCachedModels();
		this.bindPanel();
	}

	newSession() {
		return {
			profileName: "",
			protocol: "",
			model: "",
			geminiInteractionId: "",
			openaiInput: [],
			anthropicMessages: [],
			summary: "",
			transcript: [],
			estimatedChars: 0,
		};
	}

	clearMetrics() {
		this.options.metrics.textContent = "";
		this.options.metrics.title = "";
		this.options.metrics.hidden = true;
	}

	setConfig(cfg) {
		const prev = this.activeProfile();
		this.config = window.ofdgoConfig.normalizeIntelligence(cfg);
		const next = this.activeProfile();
		if ((prev?.name || "") !== (next?.name || "") || (prev?.model || "") !== (next?.model || "")) {
			this.clearMetrics();
		}
		if (!this.config.enabled) this.activeTab = "info";
		this.syncVisibility();
		this.updateMeta();
	}

	activeProfile() {
		return getActiveProfile(this.config);
	}

	syncVisibility() {
		const { metaTabs, infoTab, assistantTab, tabActions, infoContent, panel } = this.options;
		const enabled = Boolean(this.config.enabled);
		const showAssistant = enabled && this.activeTab === "assistant";
		metaTabs.hidden = !enabled;
		infoTab.dataset.selected = String(!showAssistant);
		infoTab.tabIndex = showAssistant ? -1 : 0;
		assistantTab.dataset.selected = String(showAssistant);
		assistantTab.tabIndex = showAssistant ? 0 : -1;
		tabActions.hidden = !showAssistant;
		infoContent.hidden = showAssistant;
		panel.hidden = !showAssistant;
	}

	setActiveTab(tab) {
		const target = tab === "assistant" && this.config.enabled ? "assistant" : "info";
		this.activeTab = target;
		this.syncVisibility();
		if (target === "assistant") {
			this.updateMeta();
			this.options.input.focus();
		}
	}

	updateMeta() {
		const profile = this.activeProfile();
		if (!profile) {
			this.options.quickModelLabel.textContent = "暂无配置";
			this.options.quickModelButton.title = "暂无配置";
			return;
		}
		this.options.quickModelLabel.textContent = profile.model || "未选模型";
		this.options.quickModelButton.title = profile.model ? `${profile.name} · ${profile.model}` : "切换模型";
	}

	syncSendState() {
		const { input, sendButton } = this.options;
		sendButton.textContent = this.running ? "停止" : "发送";
		sendButton.dataset.running = String(this.running);
		sendButton.disabled = !this.running && !input.value.trim();
	}

	bindPanel() {
		const { form, input, clearButton, metaTabs, infoTab, assistantTab, messages } = this.options;
		infoTab.addEventListener("click", () => this.setActiveTab("info"));
		assistantTab.addEventListener("click", () => this.setActiveTab("assistant"));
		metaTabs.addEventListener("keydown", event => {
			if (!["ArrowLeft", "ArrowRight", "Home", "End"].includes(event.key)) return;
			const target = event.target.closest("button");
			if (target !== infoTab && target !== assistantTab) return;
			event.preventDefault();
			const nextTab = event.key === "Home" ? "info" : event.key === "End" ? "assistant" : (target === infoTab ? "assistant" : "info");
			this.setActiveTab(nextTab);
			(nextTab === "assistant" ? assistantTab : infoTab).focus();
		});
		messages.addEventListener("scroll", () => {
			this.autoScroll = messages.scrollHeight - messages.scrollTop - messages.clientHeight <= 36;
		});
		form.addEventListener("submit", event => {
			event.preventDefault();
			if (this.running) {
				this.stop();
				return;
			}
			const text = input.value.trim();
			if (!text) return;
			input.value = "";
			input.style.height = "";
			input.style.overflowY = "hidden";
			this.syncSendState();
			this.sendPrompt(text);
		});
		input.addEventListener("keydown", event => {
			if (event.key === "Enter" && !event.shiftKey && !event.isComposing) {
				event.preventDefault();
				if (!this.running && input.value.trim()) form.requestSubmit();
			}
		});
		input.addEventListener("input", () => {
			input.style.height = "auto";
			const sh = input.scrollHeight;
			const nextH = Math.min(120, Math.max(36, sh));
			input.style.height = `${nextH}px`;
			input.style.overflowY = sh > 120 ? "auto" : "hidden";
			this.syncSendState();
		});
		clearButton.addEventListener("click", () => {
			if (this.running) this.stop();
			this.resetConversation();
		});
		this.syncSendState();
	}

	resetConversation() {
		this.session = this.newSession();
		this.autoScroll = true;
		this.options.messages.replaceChildren();
		this.clearMetrics();
	}

	stop() {
		this.abortController?.abort();
	}

	setRunning(flag) {
		this.running = flag;
		this.options.quickModelButton.disabled = flag;
		this.syncSendState();
	}

	scrollToBottom(force = false) {
		if (!force && !this.autoScroll) return;
		const box = this.options.messages;
		box.scrollTop = box.scrollHeight;
	}

	appendMessage(role, forceScroll = false) {
		const item = document.createElement("div");
		item.className = `ai-msg ai-msg-${role}`;
		this.options.messages.append(item);
		this.scrollToBottom(forceScroll);
		return item;
	}

	appendStepNote(stepsWrap, className, text) {
		const chip = document.createElement("div");
		chip.className = `ai-step ${className}`;
		chip.textContent = text;
		stepsWrap.append(chip);
		this.scrollToBottom();
		return chip;
	}

	async sendPrompt(userText) {
		const profile = this.activeProfile();
		if (!profile) {
			this.appendMessage("error").textContent = "请先新增配置";
			return;
		}
		let ep;
		try {
			({ ep } = validateProfile(profile, true));
		} catch (err) {
			this.appendMessage("error").textContent = err.message || "配置无效";
			return;
		}
		const protocol = profile.protocol;
		this.autoScroll = true;
		const userNode = this.appendMessage("user", true);
		userNode.textContent = userText;
		const turnNode = this.appendMessage("assistant", true);
		const stepsWrap = document.createElement("div");
		stepsWrap.className = "ai-steps";
		const thinkDetails = document.createElement("details");
		thinkDetails.className = "ai-think";
		thinkDetails.hidden = true;
		const thinkSummary = document.createElement("summary");
		const thinkBody = document.createElement("div");
		thinkBody.className = "ai-think-body";
		thinkDetails.append(thinkSummary, thinkBody);
		stepsWrap.append(thinkDetails);
		const textBody = document.createElement("div");
		textBody.className = "ai-text";
		turnNode.append(stepsWrap, textBody);
		const mdRenderer = createMarkdownStreamRenderer(textBody);

		let ownerTab = this.options.getTab();
		const finishThink = () => {
			if (!thinkDetails.hidden && thinkDetails.classList.contains("running")) {
				thinkDetails.className = "ai-think done";
				thinkSummary.textContent = "思考分析 · 已完成";
			}
		};

		const metricsEl = this.options.metrics;
		this.clearMetrics();

		const abortController = new AbortController();
		this.abortController = abortController;
		this.setRunning(true);

		const visionKey = `${protocol}|${ep}|${profile.model}`;
		const contextHeader = await this.options.getContextPrompt();
		const promptWithContext = AI_PROMPTS.buildUserTurn(contextHeader, userText);
		const turnRecord = { user: userText, steps: [], reply: "" };

		const switchedProtocol = Boolean(this.session.protocol && this.session.protocol !== protocol);
		const switchedGeminiTarget = protocol === "gemini" && Boolean((this.session.profileName && this.session.profileName !== profile.name) || (this.session.model && this.session.model !== profile.model));
		if (this.session.transcript.length && (switchedProtocol || switchedGeminiTarget)) {
			this.session.summary = AI_PROMPTS.buildFallbackSummary(this.session.summary, this.session.transcript.slice(-12));
			this.session.geminiInteractionId = "";
			if (switchedProtocol) {
				this.session.openaiInput = [];
				this.session.anthropicMessages = [];
			}
			this.session.estimatedChars = this.session.summary.length;
		}
		this.session.profileName = profile.name;
		this.session.protocol = protocol;
		this.session.model = profile.model;

		let compactedThisTurn = false;
		let overflowRetried = false;
		let visionRetried = false;
		let sentImageInStep = false;
		let fullText = "";
		let pendingThink = "";
		let renderDirty = false;
		let renderRaf = 0;

		const flushRender = () => {
			if (renderRaf) {
				cancelAnimationFrame(renderRaf);
				renderRaf = 0;
			}
			let touched = false;
			if (pendingThink) {
				thinkBody.append(document.createTextNode(pendingThink));
				pendingThink = "";
				if (thinkDetails.open) touched = true;
			}
			if (renderDirty) {
				mdRenderer.update(fullText);
				renderDirty = false;
				touched = true;
			}
			if (touched) this.scrollToBottom();
		};
		const scheduleRender = () => {
			if (renderRaf) return;
			renderRaf = requestAnimationFrame(flushRender);
		};

		const turnReqStart = performance.now();
		let firstTokenMs = 0;
		let genMs = 0;
		let stepGenStart = 0;
		let completedTokens = 0;
		let stepEstTokens = 0;
		let lastMetricPaint = 0;

		const paintSpeed = (force = false) => {
			const now = performance.now();
			if (!force && now - lastMetricPaint < 150) return;
			const activeMs = stepGenStart > 0 ? now - stepGenStart : 0;
			const totalSec = (genMs + activeMs) / 1000;
			const totalTok = completedTokens + stepEstTokens;
			if (totalTok > 0 && totalSec >= 0.08) {
				metricsEl.textContent = `${Math.max(1, Math.round(totalTok / totalSec))} token/s`;
				metricsEl.hidden = false;
				lastMetricPaint = now;
			}
		};

		const buildResumePrompt = async () => {
			const latestCtx = await this.options.getContextPrompt();
			return AI_PROMPTS.buildResumeTurn(latestCtx, userText, turnRecord.steps);
		};

		const pushUserMessage = (content = promptWithContext) => {
			if (protocol === "openai") this.session.openaiInput.push({ role: "user", content });
			else if (protocol === "anthropic") this.session.anthropicMessages.push({ role: "user", content });
		};

		const pushToolOutputs = toolOutputs => {
			if (protocol === "openai") {
				for (const { tc, text, imageBase64 } of toolOutputs) {
					this.session.openaiInput.push({ type: "function_call_output", call_id: tc.id, output: text });
					if (imageBase64) {
						this.session.openaiInput.push({
							role: "user",
							content: [
								{ type: "input_text", text: AI_PROMPTS.imagePreviewLabel },
								{ type: "input_image", image_url: `data:image/png;base64,${imageBase64}` },
							],
						});
					}
				}
			} else if (protocol === "anthropic") {
				const userContent = toolOutputs.map(({ tc, text, imageBase64 }) => {
					const blocks = [{ type: "text", text }];
					if (imageBase64) blocks.push({ type: "image", source: { type: "base64", media_type: "image/png", data: imageBase64 } });
					return { type: "tool_result", tool_use_id: tc.id, content: blocks };
				});
				this.session.anthropicMessages.push({ role: "user", content: userContent });
			}
		};

		let gotAssistantTurn = false;
		let userMsgPushedLen = -1;

		try {
			pruneSession(this.session);
			if (this.session.transcript.length >= 2 && estimateSessionChars(this.session, protocol) > CONTEXT_CHAR_LIMIT) {
				await compactSession(this.session, protocol, profile, abortController.signal, KEEP_RECENT_TURNS);
				compactedThisTurn = true;
				this.appendStepNote(stepsWrap, "done", "压缩对话 · 已精简");
			}
			userMsgPushedLen = protocol === "openai" ? this.session.openaiInput.length : protocol === "anthropic" ? this.session.anthropicMessages.length : -1;
			pushUserMessage();
			let geminiInput = promptWithContext;
			let completedNaturally = false;

			for (let step = 0; step < MAX_AGENT_STEPS; step++) {
				if (abortController.signal.aborted) break;
				pruneSession(this.session);
				if (!compactedThisTurn && step > 0 && estimateSessionChars(this.session, protocol) > CONTEXT_CHAR_LIMIT * 1.35) {
					await compactSession(this.session, protocol, profile, abortController.signal, 0, turnRecord);
					compactedThisTurn = true;
					this.appendStepNote(stepsWrap, "done", "压缩对话 · 已精简");
					const resumeText = await buildResumePrompt();
					if (protocol === "gemini") geminiInput = resumeText;
					else pushUserMessage(resumeText);
				}
				const visionEnabled = !unsupportedVision.has(visionKey);
				const tools = getActiveToolSchemas(visionEnabled);
				const systemPrompt = AI_PROMPTS.buildSystemPrompt(visionEnabled, this.session.summary);
				let turnText = "";
				stepGenStart = 0;
				stepEstTokens = 0;
				const onDelta = delta => {
					if (!delta?.text) return;
					const now = performance.now();
					if (!stepGenStart) {
						stepGenStart = now;
						if (!firstTokenMs) firstTokenMs = Math.max(1, now - turnReqStart);
					}
					stepEstTokens += estimateTokens(delta.text);
					if (delta.type === "thinking") {
						if (thinkDetails.hidden || !thinkDetails.classList.contains("running")) {
							thinkDetails.hidden = false;
							thinkDetails.className = "ai-think running";
							thinkSummary.textContent = "思考分析 · 进行中";
						}
						pendingThink += delta.text;
						scheduleRender();
					} else if (delta.type === "text") {
						finishThink();
						turnText += delta.text;
						fullText += delta.text;
						renderDirty = true;
						scheduleRender();
					} else if (delta.type === "tool") {
						finishThink();
					}
					paintSpeed();
				};
				let result;
				try {
					if (protocol === "gemini") {
						result = await streamTurnGemini(profile, systemPrompt, tools, this.session, geminiInput, onDelta, abortController.signal);
					} else if (protocol === "anthropic") {
						result = await streamTurnAnthropic(profile, systemPrompt, tools, this.session, onDelta, abortController.signal);
					} else {
						result = await streamTurnOpenAI(profile, systemPrompt, tools, this.session, onDelta, abortController.signal);
					}
				} catch (err) {
					if (sentImageInStep && !visionRetried && isVisionUnsupportedError(err)) {
						visionRetried = true;
						sentImageInStep = false;
						unsupportedVision.add(visionKey);
						geminiInput = stripSessionImages(this.session, geminiInput);
						step--;
						continue;
					}
					if (!overflowRetried && isContextOverflowError(err)) {
						overflowRetried = true;
						await compactSession(this.session, protocol, profile, abortController.signal, 0, turnRecord);
						this.appendStepNote(stepsWrap, "done", "压缩对话 · 已精简");
						const resumeText = await buildResumePrompt();
						pushUserMessage(resumeText);
						geminiInput = resumeText;
						step--;
						continue;
					}
					throw err;
				}
				gotAssistantTurn = true;
				flushRender();
				if (stepGenStart > 0) {
					genMs += Math.max(50, performance.now() - stepGenStart);
					completedTokens += result.outputTokens > 0 ? result.outputTokens : Math.max(1, Math.round(stepEstTokens));
				} else if (result.outputTokens > 0) {
					genMs += Math.max(50, performance.now() - turnReqStart);
					completedTokens += result.outputTokens;
				}
				stepGenStart = 0;
				stepEstTokens = 0;
				finishThink();
				paintSpeed(true);
				sentImageInStep = false;
				if (!result.toolCalls.length) {
					if (!fullText.trim() && !result.text.trim()) {
						fullText = "已完成";
						mdRenderer.update(fullText);
					}
					completedNaturally = true;
					break;
				}
				if (turnText && !fullText.endsWith("\n")) {
					fullText += "\n";
					mdRenderer.update(fullText);
				}
				const toolOutputs = [];
				for (const tc of result.toolCalls) {
					if (abortController.signal.aborted) {
						toolOutputs.push({ tc, text: JSON.stringify({ error: "用户已中止" }), imageBase64: "" });
						continue;
					}
					const label = formatToolLabel(tc.name, tc.args);
					const chip = this.appendStepNote(stepsWrap, "running", `${label} · 进行中`);
					let outputObj;
					let imageBase64 = "";
					try {
						if (tc.name !== "create_document" && this.options.getTab() !== ownerTab) {
							throw new Error("当前已切换文档标签");
						}
						const execRes = await this.options.executeTool(tc.name, tc.args || {});
						if (tc.name === "create_document") ownerTab = this.options.getTab();
						if (execRes?.imageBase64 && !unsupportedVision.has(visionKey)) {
							imageBase64 = execRes.imageBase64;
							sentImageInStep = true;
						}
						outputObj = execRes?.result ?? { ok: true };
						const textLabel = execRes?.detail ? `${label} · ${execRes.detail}` : label;
						chip.className = "ai-step done";
						chip.textContent = textLabel;
						turnRecord.steps.push(textLabel);
					} catch (err) {
						chip.className = "ai-step failed";
						chip.textContent = `${label} · ${err.message || err}`;
						outputObj = { error: String(err.message || err) };
					}
					this.scrollToBottom();
					toolOutputs.push({ tc, text: JSON.stringify(outputObj), imageBase64 });
				}
				if (protocol === "gemini") {
					geminiInput = toolOutputs.map(({ tc, text, imageBase64 }) => {
						const parts = [{ type: "text", text }];
						if (imageBase64) parts.push({ type: "image", data: imageBase64, mime_type: "image/png" });
						return { type: "function_result", name: tc.name, call_id: tc.id, result: parts };
					});
				} else {
					pushToolOutputs(toolOutputs);
				}
				if (abortController.signal.aborted) {
					this.appendStepNote(stepsWrap, "skipped", "已停止");
					if (protocol === "anthropic") {
						this.session.anthropicMessages.push({ role: "assistant", content: [{ type: "text", text: "已按用户指令停止当前操作。" }] });
					}
					break;
				}
			}
			if (!completedNaturally && !abortController.signal.aborted) {
				this.appendStepNote(stepsWrap, "skipped", "已达步骤上限");
				if (protocol === "anthropic") {
					this.session.anthropicMessages.push({ role: "assistant", content: [{ type: "text", text: "已达单轮步骤上限，如需继续请再次发送指令。" }] });
				}
			}
			turnRecord.reply = fullText.trim();
			this.session.transcript.push(turnRecord);
		} catch (err) {
			if (!gotAssistantTurn && userMsgPushedLen >= 0) {
				if (protocol === "openai" && this.session.openaiInput.length > userMsgPushedLen) this.session.openaiInput.length = userMsgPushedLen;
				if (protocol === "anthropic" && this.session.anthropicMessages.length > userMsgPushedLen) this.session.anthropicMessages.length = userMsgPushedLen;
			}
			if (stepGenStart > 0 && stepEstTokens > 0) {
				genMs += Math.max(50, performance.now() - stepGenStart);
				completedTokens += Math.round(stepEstTokens);
			}
			if (err?.name === "AbortError") {
				this.appendStepNote(stepsWrap, "skipped", "已停止");
			} else if (isContextOverflowError(err)) {
				this.appendStepNote(stepsWrap, "failed", "上下文超限，请清空");
			} else {
				this.appendStepNote(stepsWrap, "failed", parseAPIError(err?.message || err, err?.status));
			}
		} finally {
			flushRender();
			this.abortController = null;
			this.setRunning(false);
			finishThink();
			if (completedTokens > 0 && genMs > 0) {
				const sec = genMs / 1000;
				const speed = Math.max(1, Math.round(completedTokens / sec));
				metricsEl.textContent = `${speed} token/s`;
				metricsEl.title = `输出 ${completedTokens} token · 生成 ${sec.toFixed(1)}s${firstTokenMs ? ` · 首字 ${(firstTokenMs / 1000).toFixed(1)}s` : ""}`;
				metricsEl.hidden = false;
			} else {
				this.clearMetrics();
			}
			this.scrollToBottom();
		}
	}
}

function openFixedPopover(menu, rect, { alignRight = false, above = false, minWidth = 180, fixedWidth = 0 } = {}) {
	const width = fixedWidth || Math.max(minWidth, Math.round(rect.width));
	menu.style.position = "fixed";
	if (!alignRight) menu.style.width = `${width}px`;
	const left = alignRight
		? Math.max(8, rect.right - width)
		: Math.max(8, Math.min(window.innerWidth - width - 8, Math.round(rect.left)));
	menu.style.left = `${left}px`;
	if (!above) menu.style.top = `${rect.bottom + 4}px`;
	if (!menu.matches(":popover-open")) menu.showPopover();
	if (above) {
		const menuH = Math.min(224, menu.offsetHeight || 120);
		menu.style.top = `${Math.max(8, Math.round(rect.top - menuH - 4))}px`;
	}
	menu.scrollTop = 0;
	const selected = menu.querySelector('[data-selected="true"]');
	if (selected && selected.offsetTop + selected.offsetHeight > menu.clientHeight) {
		selected.scrollIntoView({ block: "nearest" });
	}
}

export function createAssistantFeature(api) {
	const ui = {
		metaTabs: document.querySelector("#metaTabs"),
		infoTab: document.querySelector("#metaInfoTab"),
		assistantTab: document.querySelector("#metaAssistantTab"),
		tabActions: document.querySelector("#assistantTabActions"),
		infoContent: document.querySelector("#metaInfoContent"),
		panel: document.querySelector("#assistantPanel"),
		section: document.querySelector("#assistantSection"),
		state: document.querySelector("#assistantState"),
		providerName: document.querySelector("#assistantProviderName"),
		providerToggle: document.querySelector("#assistantProviderToggle"),
		providerMenu: document.querySelector("#assistantProviderMenu"),
		addButton: document.querySelector("#assistantAddButton"),
		deleteButton: document.querySelector("#assistantDeleteButton"),
		presetMenu: document.querySelector("#assistantPresetMenu"),
		protocol: document.querySelector("#assistantProtocol"),
		endpoint: document.querySelector("#assistantEndpoint"),
		key: document.querySelector("#assistantKey"),
		keyToggle: document.querySelector("#assistantKeyToggle"),
		keyClear: document.querySelector("#assistantKeyClear"),
		model: document.querySelector("#assistantModel"),
		modelToggle: document.querySelector("#assistantModelToggle"),
		modelMenu: document.querySelector("#assistantModelMenu"),
		modelsButton: document.querySelector("#assistantModelsButton"),
		testButton: document.querySelector("#assistantTestButton"),
		metrics: document.querySelector("#assistantMetrics"),
		clearButton: document.querySelector("#assistantClearButton"),
		messages: document.querySelector("#assistantMessages"),
		form: document.querySelector("#assistantForm"),
		box: document.querySelector(".assistant-box"),
		input: document.querySelector("#assistantInput"),
		quickModelButton: document.querySelector("#assistantQuickModel"),
		quickModelLabel: document.querySelector("#assistantQuickModelLabel"),
		quickModelMenu: document.querySelector("#assistantQuickModelMenu"),
		sendButton: document.querySelector("#assistantSendButton"),
	};
	let settings = window.ofdgoConfig.defaultIntelligence();
	let busy = false;
	let saveQueue = Promise.resolve();
	const persistModelCache = (profiles = settings.profiles) => saveCachedModels(controller.cachedModels, profiles.map(p => p.name));
	const hideMenu = menu => { if (menu.matches(":popover-open")) menu.hidePopover(); };
	const renderProviderMenu = () => {
		const active = getActiveProfile(settings);
		ui.providerMenu.replaceChildren(...settings.profiles.map(prof => {
			const btn = document.createElement("button");
			btn.type = "button";
			btn.className = "assistant-preset-item";
			btn.textContent = prof.name;
			btn.dataset.selected = String(Boolean(active && prof.name === active.name));
			btn.addEventListener("click", async () => {
				hideMenu(ui.providerMenu);
				hideMenu(ui.modelMenu);
				const { next } = readFromControls();
				next.current = prof.name;
				resetKeyMask();
				await applySettings(next, true);
				api.setStatus("", false);
			});
			return btn;
		}));
		return settings.profiles.length;
	};
	const openProviderMenu = () => {
		if (!renderProviderMenu()) {
			hideMenu(ui.providerMenu);
			return;
		}
		openFixedPopover(ui.providerMenu, ui.providerName.parentElement.getBoundingClientRect());
	};
	const renderModelMenu = (filter = "") => {
		const active = getActiveProfile(settings);
		if (!active) {
			ui.modelMenu.replaceChildren();
			return 0;
		}
		const models = controller.cachedModels.get(active.name) || [];
		const current = ui.model.value.trim();
		const q = String(filter || "").trim().toLowerCase();
		const items = q ? models.filter(id => id.toLowerCase().includes(q)) : models;
		ui.modelMenu.replaceChildren(...items.map(id => {
			const btn = document.createElement("button");
			btn.type = "button";
			btn.className = "assistant-preset-item";
			btn.textContent = id;
			btn.dataset.selected = String(id === current);
			btn.addEventListener("click", async () => {
				hideMenu(ui.modelMenu);
				ui.model.value = id;
				await commitControls();
			});
			return btn;
		}));
		return items.length;
	};
	const openModelMenu = (filter = "") => {
		if (!renderModelMenu(filter)) {
			hideMenu(ui.modelMenu);
			return;
		}
		openFixedPopover(ui.modelMenu, ui.model.parentElement.getBoundingClientRect());
	};
	const collectQuickModelGroups = () => {
		const active = getActiveProfile(settings);
		if (!active) return [];
		const ordered = [active, ...settings.profiles.filter(p => p.name !== active.name)];
		const groups = [];
		for (const prof of ordered) {
			const ep = cleanEndpoint(prof.endpoint);
			const ready = Boolean(ep) && (prof.protocol !== "gemini" || Boolean(prof.key));
			if (prof.name !== active.name && !ready) continue;
			const set = new Set(controller.cachedModels.get(prof.name) || []);
			if (prof.model) set.add(prof.model);
			const models = [...set];
			if (models.length) groups.push({ profile: prof, models });
		}
		return groups;
	};
	const openQuickModelMenu = () => {
		const groups = collectQuickModelGroups();
		const activeProf = getActiveProfile(settings);
		const nodes = [];
		if (!groups.length) {
			const empty = document.createElement("div");
			empty.className = "assistant-menu-group";
			empty.textContent = activeProf ? "请先配置模型" : "请先新增配置";
			nodes.push(empty);
		} else {
			for (const { profile, models } of groups) {
				if (groups.length > 1) {
					const head = document.createElement("div");
					head.className = "assistant-menu-group";
					head.textContent = profile.name;
					nodes.push(head);
				}
				for (const id of models) {
					const btn = document.createElement("button");
					btn.type = "button";
					btn.className = "assistant-preset-item";
					btn.textContent = id;
					btn.dataset.selected = String(Boolean(activeProf && profile.name === activeProf.name && id === activeProf.model));
					btn.addEventListener("click", async () => {
						hideMenu(ui.quickModelMenu);
						const next = window.ofdgoConfig.normalizeIntelligence(settings);
						next.current = profile.name;
						next.profiles = next.profiles.map(p => p.name === profile.name ? { ...p, model: id } : p);
						await applySettings(next, true);
					});
					nodes.push(btn);
				}
			}
		}
		ui.quickModelMenu.replaceChildren(...nodes);
		const rect = ui.box.getBoundingClientRect();
		openFixedPopover(ui.quickModelMenu, rect, { above: true, fixedWidth: Math.max(196, Math.round(rect.width)) });
	};
	const resetKeyMask = () => {
		ui.key.type = "password";
		ui.keyToggle.textContent = "显示";
	};
	const syncActionButtons = () => {
		const active = getActiveProfile(settings);
		const hasActive = Boolean(active);
		const proto = ui.protocol.value || active?.protocol || "gemini";
		const hasEndpoint = Boolean(cleanEndpoint(ui.endpoint.value));
		const hasKey = Boolean(ui.key.value.trim());
		const hasModel = Boolean(ui.model.value.trim());
		const authReady = proto !== "gemini" || hasKey;
		ui.addButton.disabled = busy;
		ui.deleteButton.disabled = busy || !hasActive;
		ui.keyClear.disabled = busy || !hasActive || !hasKey;
		ui.modelsButton.disabled = busy || !hasActive || !hasEndpoint || !authReady;
		ui.testButton.disabled = busy || !hasActive || !hasEndpoint || !hasModel || !authReady;
	};
	const syncControls = () => {
		const cfg = settings;
		const active = getActiveProfile(cfg);
		const hasActive = Boolean(active);
		const radio = ui.section.querySelector(`input[name="assistantEnabled"][value="${cfg.enabled ? "true" : "false"}"]`);
		if (radio) radio.checked = true;
		ui.state.textContent = cfg.enabled ? "已开启" : "已关闭";
		ui.providerName.value = active ? active.name : "";
		ui.providerName.disabled = !hasActive;
		ui.providerToggle.hidden = !hasActive;
		ui.protocol.value = active ? active.protocol : "gemini";
		ui.protocol.disabled = !hasActive;
		ui.endpoint.value = active ? active.endpoint : "";
		ui.endpoint.disabled = !hasActive;
		ui.key.value = active ? active.key : "";
		ui.key.disabled = !hasActive;
		ui.keyToggle.disabled = !hasActive;
		ui.model.value = active ? active.model : "";
		ui.model.disabled = !hasActive;
		ui.modelToggle.hidden = !hasActive || (controller.cachedModels.get(active.name) || []).length === 0;
		syncActionButtons();
	};
	const readFromControls = () => {
		const next = window.ofdgoConfig.normalizeIntelligence(settings);
		next.enabled = ui.section.querySelector('input[name="assistantEnabled"]:checked')?.value === "true";
		const prev = getActiveProfile(next);
		if (!prev) return { next, hostChanged: false, nameError: "" };
		const protocol = ui.protocol.value || prev.protocol;
		const endpoint = cleanEndpoint(ui.endpoint.value);
		const prevHost = endpointHost(prev.endpoint);
		const nextHost = endpointHost(endpoint);
		const hostChanged = Boolean(prevHost && nextHost && prevHost !== nextHost);
		const endpointChanged = prev.endpoint !== endpoint;
		const protocolChanged = prev.protocol !== protocol;
		let key = ui.key.value.trim();
		let model = ui.model.value.trim();
		if (hostChanged) {
			key = "";
			model = "";
			ui.key.value = "";
			ui.model.value = "";
		}
		const typedName = ui.providerName.value.trim();
		let name = prev.name;
		let nameError = "";
		if (!typedName) {
			nameError = "配置名不能为空";
			ui.providerName.value = prev.name;
		} else if (typedName !== prev.name) {
			if (next.profiles.some(p => p.name !== prev.name && p.name === typedName)) {
				nameError = "配置名已存在";
				ui.providerName.value = prev.name;
			} else {
				name = typedName;
			}
		}
		const renamed = name !== prev.name;
		next.profiles = next.profiles.map(p => p.name === prev.name ? { name, protocol, endpoint, key, model } : p);
		next.current = name;
		if (renamed) {
			const cached = controller.cachedModels.get(prev.name);
			controller.cachedModels.delete(prev.name);
			if (cached) controller.cachedModels.set(name, cached);
			if (controller.session.profileName === prev.name) controller.session.profileName = name;
		}
		if (endpointChanged || protocolChanged) controller.cachedModels.delete(name);
		if (renamed || endpointChanged || protocolChanged) persistModelCache(next.profiles);
		return { next, hostChanged, nameError };
	};
	const applySettings = (raw, persist = true) => {
		const target = window.ofdgoConfig.normalizeIntelligence(raw);
		if (!persist) {
			settings = target;
			syncControls();
			controller.setConfig(settings);
			return Promise.resolve(true);
		}
		const task = saveQueue.catch(() => {}).then(async () => {
			const prev = settings;
			settings = target;
			syncControls();
			controller.setConfig(settings);
			try {
				settings = await saveIntelligenceConfig(settings);
				syncControls();
				controller.setConfig(settings);
				return true;
			} catch (err) {
				settings = prev;
				syncControls();
				controller.setConfig(settings);
				api.reportError(err);
				return false;
			}
		});
		saveQueue = task;
		return task;
	};
	const commitControls = async () => {
		const { next, hostChanged, nameError } = readFromControls();
		let saved = true;
		if (!sameIntelligenceConfig(settings, next)) saved = await applySettings(next, true);
		if (nameError) api.setStatus(nameError, false);
		else if (hostChanged) api.setStatus("地址已变，密钥已清", false);
		return { saved, hostChanged, nameError };
	};
	const setBusy = flag => {
		busy = flag;
		syncActionButtons();
	};
	const flashBox = (pageIndex, box) => {
		const shell = api.pageView.pageShell(pageIndex);
		const surface = shell?._surface;
		const page = api.getState().doc?.pages?.[pageIndex];
		if (!surface || !page || !box) return;
		const mark = document.createElement("div");
		mark.className = "ai-flash-box";
		const x = Math.max(0, Number(box.x) || 0), y = Math.max(0, Number(box.y) || 0);
		const w = Math.max(4, Number(box.w) || 20), h = Math.max(4, Number(box.h) || 10);
		Object.assign(mark.style, { left: `${x * api.mmToPx}px`, top: `${y * api.mmToPx}px`, width: `${Math.min(page.width - x, w) * api.mmToPx}px`, height: `${Math.min(page.height - y, h) * api.mmToPx}px` });
		surface.append(mark);
		window.setTimeout(() => mark.remove(), 1250);
	};
	const navigatePage = async (pageIndex, box = null, highlight = false) => {
		if (api.getState().pageIndex !== pageIndex) {
			await api.renderPage(pageIndex);
		}
		if (highlight && box) flashBox(pageIndex, box);
	};
	const getSelectedObjects = () => api.canvasEditor.selected ? (api.canvasEditor.selected.items || [api.canvasEditor.selected]).map(it => ({ id: it.id, type: it.type, x: it.x, y: it.y, width: it.width, height: it.height, text: it.text || "" })) : [];
	const ensureEditing = async () => {
		const cur = api.getState();
		if (!cur.doc) throw new Error("未开文档");
		if (cur.editing) return;
		if (api.editButton.disabled) throw new Error("当前不可进入编辑");
		api.editButton.click();
		for (let i = 0; i < 120; i++) {
			if (api.getState().editing && !document.body.hasAttribute("data-busy")) return;
			await new Promise(r => window.setTimeout(r, 50));
		}
		if (!api.getState().editing) throw new Error("无法进入编辑");
	};
	const ensureFontCatalog = async (needInit = false) => {
		const tab = api.getTab();
		if (needInit && !tab.state.textFontInitialized) {
			await api.ensureEngine(tab).catch(() => {});
			await api.initFont(tab).catch(() => {});
		}
		if (!tab.state.textFonts?.length) {
			try { api.updateFonts(null, true); } catch {}
		}
		return tab;
	};
	const listAvailableFonts = async (limit = 16, needInit = false) => {
		const tab = await ensureFontCatalog(needInit);
		return pickPromptFontNames(tab.state.textFonts || [], limit);
	};
	const getContextPrompt = async () => {
		const cur = api.getState();
		const fonts = await listAvailableFonts(16, Boolean(cur.doc));
		return AI_PROMPTS.buildContextHeader(cur, fonts);
	};
	const resolveFont = async (requested = "", options = {}) => {
		const tab = await ensureFontCatalog(true);
		const fonts = (tab.state.textFonts || []).filter(f => !f.disabled);
		const needBytes = Boolean(options?.needBytes);
		let choice = requested ? findFontChoice(fonts, requested) : null;
		if (choice && needBytes && choice.embedded) {
			const external = findFontChoice(fonts.filter(f => !f.embedded), requested);
			if (external) choice = external;
		}
		if (!choice) {
			const embedded = !needBytes ? fonts.find(f => f.embedded) : null;
			if (embedded) return { fontID: embedded.id.slice(9), bytes: null, name: embedded.name || "", choiceKey: embedded.id || "" };
			choice = tab.state.textDefaults.fontChoice || fonts.find(f => !f.embedded) || fonts[0];
		}
		if (!choice) return { fontID: "", bytes: null, name: "", choiceKey: "" };
		if (choice.embedded && choice.id?.startsWith("embedded:")) {
			const fontID = choice.id.slice(9);
			if (!needBytes) return { fontID, bytes: null, name: choice.name || "", choiceKey: choice.id };
			const loaded = await api.callWASM("ofdgoEditorFont", fontID, false).catch(() => null);
			return { fontID, bytes: loaded?.bytes || null, name: choice.name || "", choiceKey: choice.id };
		}
		const bytes = await api.readFont(choice, tab);
		return { fontID: "", bytes, name: choice.name || choice.fullName || "", choiceKey: choice.id || choice.key || choice.name || "" };
	};
	const createBlankDocument = async (title, width, height) => {
		const w = Number.isFinite(width) && width > 20 ? width : 210, h = Number.isFinite(height) && height > 20 ? height : 297;
		const docTitle = String(title || "未命名").trim() || "未命名";
		const target = await api.openTargetTab();
		await api.ensureEngine(target);
		const doc = await api.callTab(target, "ofdgoCreateDocument", docTitle, w, h, target.state.renderAnnotations);
		await api.finishCreate(target, doc);
		return { title: docTitle, width: w, height: h, pageCount: doc.pageCount };
	};
	const toolContext = {
		getState: api.getState,
		requireDoc: () => {
			const st = api.getState();
			if (!st.doc) throw new Error("未开文档");
			return st;
		},
		callWASM: api.callWASM,
		changeDocument: api.changeDocument,
		navigatePage,
		getSelectedObjects,
		ensureEditing,
		listAvailableFonts,
		resolveFont,
		createBlankDocument,
	};
	const executeTool = async (name, args) => {
		const tool = TOOL_MAP.get(name);
		if (!tool) throw new Error(`未知工具：${name}`);
		return tool.run(toolContext, args || {});
	};
	const controller = new AssistantController({
		metaTabs: ui.metaTabs,
		infoTab: ui.infoTab,
		assistantTab: ui.assistantTab,
		tabActions: ui.tabActions,
		infoContent: ui.infoContent,
		panel: ui.panel,
		form: ui.form,
		input: ui.input,
		quickModelButton: ui.quickModelButton,
		quickModelLabel: ui.quickModelLabel,
		sendButton: ui.sendButton,
		metrics: ui.metrics,
		clearButton: ui.clearButton,
		messages: ui.messages,
		getTab: api.getTab,
		getContextPrompt,
		executeTool,
	});
	ui.quickModelButton.addEventListener("click", () => {
		if (controller.running) return;
		if (ui.quickModelMenu.matches(":popover-open")) hideMenu(ui.quickModelMenu);
		else openQuickModelMenu();
	});
	ui.presetMenu.replaceChildren(...AI_PRESETS.map(preset => {
		const btn = document.createElement("button");
		btn.type = "button";
		btn.className = "assistant-preset-item";
		btn.textContent = preset.label;
		btn.addEventListener("click", async () => {
			hideMenu(ui.presetMenu);
			const { next } = readFromControls();
			const name = uniqueProfileName(preset.label, next.profiles);
			next.profiles = [...next.profiles, { name, protocol: preset.protocol, endpoint: preset.endpoint, key: "", model: "" }];
			next.current = name;
			resetKeyMask();
			if (await applySettings(next, true)) api.setStatus("已新增", false);
		});
		return btn;
	}));
	ui.addButton.addEventListener("click", () => {
		if (ui.presetMenu.matches(":popover-open")) hideMenu(ui.presetMenu);
		else openFixedPopover(ui.presetMenu, ui.addButton.getBoundingClientRect(), { alignRight: true, fixedWidth: 196 });
	});
	ui.deleteButton.addEventListener("click", async () => {
		hideMenu(ui.providerMenu);
		hideMenu(ui.modelMenu);
		const next = window.ofdgoConfig.normalizeIntelligence(settings);
		const active = getActiveProfile(next);
		if (!active) return;
		controller.cachedModels.delete(active.name);
		const remain = next.profiles.filter(p => p.name !== active.name);
		next.profiles = remain;
		next.current = remain.length ? remain[0].name : "";
		resetKeyMask();
		if (await applySettings(next, true)) {
			persistModelCache(next.profiles);
			api.setStatus("已删除", false);
		}
	});
	ui.providerToggle.addEventListener("click", () => {
		if (ui.providerMenu.matches(":popover-open")) hideMenu(ui.providerMenu);
		else openProviderMenu();
	});
	ui.providerName.addEventListener("keydown", event => {
		if (event.key === "ArrowDown") {
			event.preventDefault();
			openProviderMenu();
		} else if (event.key === "Escape" && ui.providerMenu.matches(":popover-open")) {
			event.preventDefault();
			hideMenu(ui.providerMenu);
		}
	});
	ui.modelToggle.addEventListener("click", () => {
		if (ui.modelMenu.matches(":popover-open")) hideMenu(ui.modelMenu);
		else openModelMenu("");
	});
	ui.model.addEventListener("keydown", event => {
		if (event.key === "ArrowDown") {
			event.preventDefault();
			openModelMenu("");
		} else if (event.key === "Escape" && ui.modelMenu.matches(":popover-open")) {
			event.preventDefault();
			hideMenu(ui.modelMenu);
		}
	});
	ui.keyToggle.addEventListener("click", () => {
		const show = ui.key.type === "password";
		ui.key.type = show ? "text" : "password";
		ui.keyToggle.textContent = show ? "隐藏" : "显示";
	});
	ui.keyClear.addEventListener("click", async () => {
		if (!getActiveProfile(settings)) return;
		ui.key.value = "";
		const res = await commitControls();
		if (res.saved && !res.nameError) api.setStatus("已清空", false);
	});
	ui.protocol.addEventListener("change", async () => {
		hideMenu(ui.modelMenu);
		const { next, nameError } = readFromControls();
		const active = getActiveProfile(next);
		if (!active) return;
		const protocol = ui.protocol.value || "gemini";
		const endpoint = !active.endpoint && protocol === "gemini" ? GEMINI_ENDPOINT : active.endpoint;
		controller.cachedModels.delete(active.name);
		next.profiles = next.profiles.map(p => p.name === active.name ? { ...p, protocol, endpoint } : p);
		if (await applySettings(next, true)) {
			persistModelCache(next.profiles);
			api.setStatus(nameError || "", false);
		}
	});
	for (const radio of ui.section.querySelectorAll('input[type="radio"]')) {
		radio.addEventListener("change", () => {
			api.setStatus("", false);
			void commitControls();
		});
	}
	for (const input of [ui.providerName, ui.endpoint, ui.key, ui.model]) {
		input.addEventListener("input", () => {
			syncActionButtons();
			if (input === ui.model && ui.modelMenu.matches(":popover-open")) openModelMenu(ui.model.value);
		});
		input.addEventListener("change", () => void commitControls());
		input.addEventListener("keydown", event => {
			if (event.key === "Enter" && !event.isComposing) {
				event.preventDefault();
				event.stopPropagation();
				hideMenu(ui.providerMenu);
				hideMenu(ui.modelMenu);
				void commitControls();
			}
		});
	}
	ui.modelsButton.addEventListener("click", async () => {
		if (busy) return;
		const res = await commitControls();
		if (!res.saved || res.hostChanged || res.nameError) return;
		const active = getActiveProfile(settings);
		if (!active) return;
		setBusy(true);
		api.setStatus("正在拉取", true);
		try {
			const models = await fetchAIModels(active.protocol, active);
			controller.cachedModels.set(active.name, models);
			persistModelCache(settings.profiles);
			syncControls();
			if (!active.model && models.length) openModelMenu("");
			api.setStatus(models.length ? `已获取${models.length}项` : "无模型", false);
		} catch (err) {
			api.reportError(err);
		} finally {
			setBusy(false);
		}
	});
	ui.testButton.addEventListener("click", async () => {
		if (busy) return;
		const res = await commitControls();
		if (!res.saved || res.hostChanged || res.nameError) return;
		const active = getActiveProfile(settings);
		if (!active || !active.model) return;
		setBusy(true);
		api.setStatus("正在测试", true);
		try {
			const ms = await testAIConnection(active.protocol, active);
			api.setStatus(`连接正常 · ${ms}ms`, false);
		} catch (err) {
			api.reportError(err);
		} finally {
			setBusy(false);
		}
	});
	if (!nativeHost) {
		void applySettings(window.ofdgoConfig.read().intelligence, false);
		window.addEventListener("storage", event => {
			if (event.key === MODELS_KEY || event.key === null) {
				controller.cachedModels = loadCachedModels();
				syncControls();
			}
			if (event.key === window.ofdgoConfig.storageKey || event.key === null) {
				void applySettings(window.ofdgoConfig.read().intelligence, false);
			}
		});
	}
	return {
		applySettings,
		syncControls,
		commitControls,
	};
}
