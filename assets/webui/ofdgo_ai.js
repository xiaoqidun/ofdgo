import { aiFetch, aiStream, nativeHost } from "./ofdgo_host.js";
import { DEFAULT_FONT_FAMILIES } from "./ofdgo_font.js";

const MODELS_KEY = "ofdgo.intelligence.models";
const MODEL_LIMITS_KEY = "ofdgo.intelligence.limits";
const GEMINI_ENDPOINT = "https://generativelanguage.googleapis.com/v1";
const GEMINI_NON_CHAT_RE = /(embedding|imagen|veo|aqa|tts|audio|robotics|computer-use|lyria|nano-banana|-image\b|^antigravity|^deep-research)/i;
const DEFAULT_CONTEXT_TOKENS = 120000;
const DEFAULT_OUTPUT_TOKENS = 16384;
const MAX_REQUEST_OUTPUT_TOKENS = 65536;
const MAX_STEP_TOOL_TOKENS = 64000;
const MAX_SINGLE_TOOL_TOKENS = 32000;
const MAX_FOLD_TOOL_TOKENS = 2400;
const CONTENT_STORE_MAX_ITEMS = 64;
const CONTENT_STORE_MAX_CHARS = 24 * 1024 * 1024;
const CONTENT_STORE_MAX_ENTRY_CHARS = 6 * 1024 * 1024;
const MULTI_PAGE_COLLECT_CHAR_LIMIT = 4 * 1024 * 1024;
const AI_BASE64_ASYNC_THRESHOLD = 65536;
const AI_INVOICE_CONCURRENCY = 4;
const AI_MSG_WINDOW_THRESHOLD = 40;
const AI_MSG_KEEP_RECENT = 20;
const AI_MSG_OVERSCAN_PX = 400;
const MAX_OUTLINE_NODES = 5000;
const MAX_CONSECUTIVE_OVERFLOW_RETRIES = 3;
const KEEP_RECENT_TURNS = 4;
const MAX_IN_TURN_IMAGES = 4;
const MAX_PENDING_IMAGES = 5;
const MAX_SESSION_IMAGES = 20;
const MAX_SESSION_IMAGE_BYTES = 64 * 1024 * 1024;
const MAX_IMAGE_FILE_BYTES = 20 * 1024 * 1024;
const VISION_IMAGE_MAX_DIM = 1600;
const VISION_IMAGE_COMPRESS_THRESHOLD = 1536 * 1024;
const VISION_IMAGE_MAX_SIDE = 1800;
const THUMB_IMAGE_MAX_DIM = 96;
const MAX_CONSECUTIVE_TOOL_ERRORS = 3;
const KEEP_IN_TURN_FULL_TOOLS = 3;
const IMAGE_FILE_EXT_RE = /\.(?:png|jpe?g|gif|webp|bmp)$/i;
const PT_TO_MM = 25.4 / 72;
const SVG_RENDER_DPI = 300;
const SVG_MAX_PIXEL_DIM = 2400;
const STREAM_RETRY_DELAYS = [1200, 2800];
const SVG_ALLOWED_TAGS = new Set([
	"svg", "g", "defs", "title", "desc", "path", "rect", "circle", "ellipse",
	"line", "polyline", "polygon", "text", "tspan", "lineargradient", "radialgradient",
	"stop", "clippath", "mask", "marker", "pattern", "symbol", "use", "style",
]);
const ORDER_ALIASES = { front: "top", top: "top", back: "bottom", bottom: "bottom", forward: "up", up: "up", backward: "down", down: "down" };
let itemMetricsVersion = 1;
let lastSystemPromptText = "";
let lastSystemPromptTokens = 0;
const LINE_SHAPES = new Set(["line", "arrow", "double-arrow"]);
const FRAMED_SHAPES = new Set([
	"rectangle", "rounded-rectangle", "ellipse", "triangle", "diamond", "hexagon",
	"star", "callout", "check", "cross", "checkbox", "crossbox",
]);
const OPEN_SHAPES = new Set(["line", "arrow", "double-arrow", "check", "cross", "checkbox", "crossbox"]);
const BARCODE_KINDS = new Set(["qr", "code128", "ean13", "pdf417"]);
const BARCODE_DEFAULTS = {
	qr: { width: 30, height: 30, errorLevel: "M", showText: false },
	code128: { width: 50, height: 18, errorLevel: "", showText: true },
	ean13: { width: 38, height: 22, errorLevel: "", showText: true },
	pdf417: { width: 64, height: 20, errorLevel: "2", showText: false },
};
const DASH_PRESETS = { solid: "", dash: "3 2", dot: "0.3 1.5", dashdot: "3 1.5 0.3 1.5" };
const CAP_MAP = { butt: "Butt", round: "Round", square: "Square" };
const JOIN_MAP = { miter: "Miter", round: "Round", bevel: "Bevel" };
const SVG_ALIGN_SET = new Set(["left", "center", "right"]);
const MODEL_FETCH_TIMEOUT_MS = 20000;
const RICH_RUNS_SCHEMA = {
	type: "array",
	description: "段内局部混排片段（支持局部粗体/斜体/下划线/删除线/颜色/底纹/字号pt/字体）",
	items: {
		type: "object",
		properties: {
			text: { type: "string" },
			font: { type: "string" },
			fontSize: { type: "number", description: "字号pt" },
			color: { type: "string", description: "颜色#RRGGBB或带透明度#RRGGBBAA" },
			background: { type: "string", description: "底纹#RRGGBB或带透明度#RRGGBBAA" },
			bold: { type: "boolean" },
			italic: { type: "boolean" },
			underline: { type: "boolean" },
			strikeout: { type: "boolean" },
		},
		required: ["text"],
	},
};
const FLOW_RUNS_SCHEMA = {
	type: "array",
	description: "段内局部混排片段（支持局部粗体/斜体/下划线/删除线/颜色/底纹/字号pt/字体/行内链接）",
	items: {
		type: "object",
		properties: {
			...RICH_RUNS_SCHEMA.items.properties,
			link: {
				type: "object",
				description: "可选行内可点击链接（外部uri或文档内部1基page与可选top纵坐标mm）",
				properties: {
					uri: { type: "string", description: "外部网址" },
					page: { type: "integer", description: "内部跳转页码（从1开始）" },
					top: { type: "number", description: "可选目标页纵坐标mm" },
				},
			},
		},
		required: ["text"],
	},
};
const GRADIENT_SCHEMA = {
	type: "object",
	description: "标准OFD矢量渐变（支持linear线性与radial径向及色标透明度）",
	properties: {
		type: { type: "string", enum: ["linear", "radial"], description: "渐变类型，默认linear" },
		angle: { type: "number", description: "linear角度（度），0为左到右，90为上到下，默认0" },
		stops: {
			type: "array",
			description: "至少2个色标，按offset(0-1)排列",
			items: {
				type: "object",
				properties: {
					offset: { type: "number", description: "位置0至1" },
					color: { type: "string", description: "颜色#RRGGBB或#RRGGBBAA" },
				},
				required: ["offset", "color"],
			},
		},
	},
	required: ["stops"],
};
const unsupportedVision = new Set();
const unsupportedMultimodalToolOutput = new Set();

const AI_PRESETS = [
	{ id: "custom", label: "自由配置", protocol: "openai", endpoint: "" },
	{ id: "gemini", label: "Google Gemini", protocol: "gemini", endpoint: GEMINI_ENDPOINT },
	{ id: "deepseek-openai", label: "DeepSeek (OpenAI)", protocol: "openai", endpoint: "https://api.deepseek.com/v1" },
	{ id: "deepseek-anthropic", label: "DeepSeek (Anthropic)", protocol: "anthropic", endpoint: "https://api.deepseek.com/anthropic/v1" },
];

const FONT_GROUPS = [
	{ id: "dengxian", label: "等线", aliases: ["等线", "dengxian", "deng"], fallback: ["yahei", "pingfang", "notosans", "heiti"] },
	{ id: "yahei", label: "微软雅黑", aliases: ["微软雅黑", "microsoftyahei", "microsoftyaheiui", "msyh", "雅黑"], fallback: ["dengxian", "pingfang", "notosans", "heiti"] },
	{ id: "pingfang", label: "苹方", aliases: ["苹方", "苹方简", "苹方简体", "pingfangsc", "pingfang"], fallback: ["notosans", "yahei", "dengxian", "heiti"] },
	{ id: "notosans", label: "思源黑体", aliases: ["思源黑体", "思源黑体cn", "notosanssc", "notosanscjksc", "sourcehansanssc", "sourcehansanscn", "sourcehansans"], fallback: ["pingfang", "yahei", "dengxian", "heiti"] },
	{ id: "heiti", label: "黑体", aliases: ["黑体", "simhei", "heiti", "stheiti", "heitisc", "fzhei"], fallback: ["yahei", "pingfang", "notosans", "dengxian"] },
	{ id: "songti", label: "宋体", aliases: ["宋体", "simsun", "nsimsun", "songti", "stsong", "songtisc", "新宋体", "中易宋体"], fallback: ["notoserif", "fangsong", "dengxian"] },
	{ id: "notoserif", label: "思源宋体", aliases: ["思源宋体", "notoserifsc", "notoserifcjksc", "sourcehanserifsc", "sourcehanserifcn", "sourcehanserif"], fallback: ["songti", "fangsong", "dengxian"] },
	{ id: "fangsong", label: "仿宋", aliases: ["仿宋gb2312", "仿宋", "simfang", "fangsonggb2312", "fangsong", "stfangsong", "fzfangsong"], fallback: ["songti", "notoserif", "kaiti", "dengxian"] },
	{ id: "kaiti", label: "楷体", aliases: ["楷体gb2312", "楷体", "simkai", "kaitigb2312", "kaiti", "stkaiti", "kaitisc", "fzkai", "biaokai"], fallback: ["fangsong", "songti", "notoserif", "dengxian"] },
	{ id: "xiaobiaosong", label: "方正小标宋简体", aliases: ["方正小标宋简体", "方正小标宋", "小标宋简体", "小标宋", "fzxbsjw", "fzxbsjt", "fzxiaobiaosongb05s", "fzxiaobiaosong"], fallback: ["zhongsong", "songti", "notoserif", "yahei", "dengxian"] },
	{ id: "zhongsong", label: "华文中宋", aliases: ["华文中宋", "stzhongsong"], fallback: ["songti", "notoserif", "dengxian"] },
	{ id: "lisu", label: "隶书", aliases: ["隶书", "lisu", "simli"], fallback: ["kaiti", "songti"] },
	{ id: "youyuan", label: "幼圆", aliases: ["幼圆", "youyuan"], fallback: ["yahei", "dengxian"] },
	{ id: "xingkai", label: "华文行楷", aliases: ["华文行楷", "stxingkai"], fallback: ["kaiti", "fangsong"] },
	{ id: "xinwei", label: "华文新魏", aliases: ["华文新魏", "stxinwei"], fallback: ["zhongsong", "songti"] },
];

const FONT_GROUP_MAP = new Map(FONT_GROUPS.map(g => [g.id, g]));
const FALLBACK_CHINESE_FONTS = ["黑体", "宋体", "仿宋", "楷体"];
const CONTEXT_WEEKDAYS = ["周日", "周一", "周二", "周三", "周四", "周五", "周六"];

function formatContextTime(now = new Date()) {
	const pad2 = n => String(n).padStart(2, "0");
	let tz = "";
	try {
		tz = Intl.DateTimeFormat().resolvedOptions().timeZone || "";
	} catch {}
	const offsetMin = -now.getTimezoneOffset();
	let tzLabel;
	if (offsetMin === 480 && (tz === "Asia/Shanghai" || !tz)) {
		tzLabel = "中国标准时间 UTC+08:00";
	} else {
		const sign = offsetMin >= 0 ? "+" : "-";
		const abs = Math.abs(offsetMin);
		const utcText = `UTC${sign}${pad2(Math.floor(abs / 60))}:${pad2(abs % 60)}`;
		tzLabel = tz ? `${tz} ${utcText}` : utcText;
	}
	return `${now.getFullYear()}-${pad2(now.getMonth() + 1)}-${pad2(now.getDate())} ${pad2(now.getHours())}:${pad2(now.getMinutes())}（${CONTEXT_WEEKDAYS[now.getDay()]}，${tzLabel}）`;
}

const AI_PROMPTS = {
	testPing: "Say OK",
	omittedImage: "[历史图片已省略]",
	payloadStrippedImage: "[因单次请求体积超限已省略本步图片，请继续基于文本与工具数据处理]",
	unsupportedVision: "[当前模型不支持看图，已略过图片输入；仍可读取页面文本/对象或按imageRef插入本地图片]",
	imagePreviewLabel: "页面预览图：",
	buildSystemPrompt(visionEnabled, summary = "") {
		const rules = [
			"单位与色彩：坐标尺寸用mm，字号行距用pt；页码与表格行列均从1开始；颜色支持#RRGGBB与#RRGGBBAA。",
			"字体与字符：优先选用[当前状态]列出的可用字体，无匹配时省略font由引擎默认处理，勿臆造字体名；文档内容禁止输出Emoji与生僻装饰符号以免缺字。",
			"事实与安全：严格以工具真实返回为准，绝不编造；信息脱敏必须用redact_by_pattern，严禁用图形遮挡假脱敏。",
			"新建与修改：仅未开文档或明确要求另建时调create_document，同轮勿重复新建；改删前先定位，外部散行用edit_paragraph，批量改字用replace_text，表格/发票/批注水印/眉脚/目录均走对应专用工具，避免删除重建。",
			"排版与续排：成篇文档首选append_flow_content自动分页，长文按章节分批续排（传入上批endPage与cursorY）直至完整交付；封面与自由版式组合图形、条码、SVG、图片、文字及layout_objects，保持层级清晰、留白克制、无重叠截断。",
			"执行与核验：互不依赖的只读查询可并行调用，未编辑Office文档查原生公式、修订、批注回复或备注优先调inspect_office_source；写操作顺序执行" + (visionEnabled ? "；复杂排版落位后集中调用一次inspect_page_image巡检并按需微调。" : "。"),
			"跨标签协作：其他已开标签均为只读来源，查询、导出、拆分、拼图与提图工具均可传tabId直接处理而不改动源文件；跨标签复制页面、对象、图片或附件用copy_from_tab，insert_image与流式image块可传sourceTabId借图；所有编辑修改仅作用于当前标签。",
			"用简洁中文回复最终结果，不使用表情符号。",
		];
		const lines = [
			"你是OFDGo智能体，通过工具解读、排版、绘图、脱敏、拼拆、导出与编辑当前OFD/PDF/XPS/OXPS/DOCX/XLSX/PPTX文档，每次编辑实时生效且可撤销。",
			"原则：",
			...rules.map((r, i) => `${i + 1}.${r}`),
		];
		if (summary) lines.push("", "[对话摘要]", summary);
		return lines.join("\n");
	},
	buildContextHeader(cur, fonts, noLocalFont = false, selected = [], attachments = [], otherTabs = []) {
		const timeHint = `时间：${formatContextTime()}。`;
		const fontHint = fonts.length
			? `可用字体：${fonts.join("、")}。`
			: (noLocalFont ? "当前浏览器尚未载入可用字体（编辑或新建排版需用户先在右侧“文档”面板点击“系统/添加”载入字体）。" : "");
		const kindLabels = { richText: "富文本", text: "文字", table: "表格", path: "图形", image: "图片", barcode: "条码", annotation: "批注", signature: "签章", composite: "组合" };
		let selHint = "";
		if (Array.isArray(selected) && selected.length) {
			const parts = selected.slice(0, 6).map(it => {
				const baseKind = kindLabels[it.kind] || it.type || "对象";
				const k = it.barcode?.kind ? `${baseKind}(${it.barcode.kind})` : baseKind;
				const snippet = String(it.barcode?.content || it.text || "").replace(/\s+/g, " ").trim().slice(0, 24);
				return `${k} id=${it.id} 第${it.page}页 (${roundMM(it.x)},${roundMM(it.y)} ${roundMM(it.width)}×${roundMM(it.height)}mm${snippet ? ` “${snippet}”` : ""})`;
			});
			const extraIDs = selected.slice(6).map(it => String(it.id || "").trim()).filter(Boolean);
			const extraHint = extraIDs.length ? `；其余id=${extraIDs.slice(0, 44).join(",")}${extraIDs.length > 44 ? " 等" : ""}` : "";
			selHint = `当前选择：${selected.length}项（${parts.join("；")}${extraHint}）。`;
		}
		let attHint = "";
		if (Array.isArray(attachments) && attachments.length) {
			attHint = `已贴图片：${attachments.map(a => `${a.ref}(${a.width}×${a.height}px)`).join("、")}。`;
		}
		let tabsHint = "";
		if (Array.isArray(otherTabs) && otherTabs.length) {
			tabsHint = `其他已开标签：${otherTabs.slice(0, 16).map(t => `#${t.id} ${t.name}(${t.format},${t.pages}页)`).join("、")}${otherTabs.length > 16 ? " 等" : ""}（只读来源，查询及导出/拆分/拼图/提图可传tabId，复制到当前标签用copy_from_tab）。`;
		}
		return cur.doc
			? `${timeHint}文件：${cur.fileName || cur.doc.title || "未命名"}，标题：${cur.doc.title || "-"}，当前：第${cur.pageIndex + 1}页（共${cur.doc.pageCount}页），${cur.editing ? "编辑状态" : "阅读状态"}。${selHint}${attHint}${tabsHint}${fontHint}`
			: `${timeHint}未打开文档。${attHint}${tabsHint}${fontHint}`;
	},
	buildAttachmentNote(list) {
		if (!Array.isArray(list) || !list.length) return "";
		return `本轮附带图片：${list.map(a => `${a.ref}(${a.width}×${a.height}px)`).join("、")}，可用insert_image或流式image块(传imageRef)，或update_object(传replaceImage)使用。`;
	},
	buildUserTurn(ctxHeader, userText) {
		return ctxHeader ? `[当前状态]\n${ctxHeader}\n\n[用户请求]\n${userText}` : userText;
	},
	buildResumeTurn(ctxHeader, userText, steps, memory = null) {
		const base = AI_PROMPTS.buildUserTurn(ctxHeader, userText);
		const sections = [base];
		if (steps.length) {
			const recent = steps.length > 30 ? `（共${steps.length}步，最近30步：${steps.slice(-30).join("、")}）` : steps.join("、");
			sections.push(`[本轮进度]\n${recent}`);
		}
		if (memory) {
			const memLines = [];
			if (memory.lastFlow) {
				memLines.push(`最近流式续排游标：startPage=${memory.lastFlow.endPage}, startY=${memory.lastFlow.cursorY}mm（已排版第${memory.lastFlow.startPage}-${memory.lastFlow.endPage}页）`);
			}
			if (memory.readPages?.length) {
				memLines.push(`已读文本页码：${memory.readPages.slice(-10).join("、")}`);
			}
			if (memory.recentObjects?.length) {
				memLines.push(`近期对象：${memory.recentObjects.slice(-8).join("；")}`);
			}
			if (memory.cachedContents?.length) {
				memLines.push(`已缓存大内容（可用read_content按id分段续读或query检索）：${memory.cachedContents.join("、")}`);
			}
			if (memory.droppedTools?.length) {
				memLines.push(`因上下文超限已精简刚返回的工具结果：${memory.droppedTools.join("、")}（切勿以相同参数重复全量读取，请改用read_content、分页或缩小范围查询后继续）`);
			}
			if (memLines.length) sections.push(`[工作记忆]\n${memLines.join("\n")}`);
		}
		if (sections.length === 1) return base;
		sections.push("历史对话已压缩，请结合[当前状态]、[本轮进度]与[工作记忆]无缝继续全部未完成步骤，切勿重复新建文档、重复写入已完成章节或提前结束。");
		return sections.join("\n\n");
	},
	continueTruncated: "上一条输出因单次长度上限被截断，请紧接上文继续输出并完成全部剩余内容，切勿重复已输出部分。",
	truncatedToolArgsError: "工具参数JSON不完整（可能因单次输出过长被截断），请拆分为较小批次（例如按章节分批调用append_flow_content）继续完成剩余内容，切勿重复已写入部分。",
	buildCompactPrompt(summary, transcript) {
		return [
			"请将以下文档编辑对话历史压缩为800至1200字的高保真中文摘要，完整保留：1）用户核心目标、格式规范与具体参数约定；2）文档关键结构、流式续排游标、已完成章节进度及对象/页码信息；3）待办或未完事项。仅输出摘要正文。",
			summary ? `[已有摘要]\n${summary}` : "",
			transcript ? `[近期记录]\n${transcript}` : "",
		].filter(Boolean).join("\n\n");
	},
	buildFallbackSummary(summary, records) {
		const parts = [];
		if (summary) parts.push(summary.slice(0, 1600));
		for (const rec of records) {
			const steps = rec.steps?.length ? `（共${rec.steps.length}步：${rec.steps.slice(-20).join("、")}）` : "";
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

function signedPtToMM(pt) {
	const n = Number(pt);
	if (!Number.isFinite(n) || n === 0) return 0;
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
	return String(name || "").replace(/\.(?:ttf|otf|ttc|otc)$/i, "").toLowerCase().replace(/[\s_-]+/g, "");
}

function fontChoiceKeys(f) {
	return [
		f.menuFamily, f.fullName, f.name, f.family, f.fontName, f.postscriptName,
		...(Array.isArray(f.names) ? f.names : []),
		typeof f.id === "string" && f.id.startsWith("embedded:") ? f.id.slice(9) : "",
	].map(normFontKey).filter(Boolean);
}

function findFontGroup(q) {
	if (!q) return null;
	for (const g of FONT_GROUPS) {
		if (g.aliases.some(a => normFontKey(a) === q)) return g;
	}
	let best = null;
	let bestLen = 0;
	for (const g of FONT_GROUPS) {
		for (const a of g.aliases) {
			const ak = normFontKey(a);
			if ((ak.length >= 6 || /[\u4e00-\u9fff]/.test(ak)) && ak.length > bestLen && q.includes(ak)) {
				best = g;
				bestLen = ak.length;
			}
		}
	}
	return best;
}

function fontChoiceLabel(f) {
	const rich = String(f?.menuFamily || f?.fullName || f?.family || "").trim();
	if (rich) return rich;
	const raw = String(f?.name || "").trim().replace(/\.(?:ttf|otf|ttc|otc)$/i, "");
	if (!raw) return "";
	const key = normFontKey(raw);
	const exact = FONT_GROUPS.find(g => g.aliases.some(a => normFontKey(a) === key));
	return exact ? exact.label : raw;
}

function raceAbort(promise, signal) {
	if (!signal) return promise;
	if (signal.aborted) return Promise.reject(new DOMException("已中止请求", "AbortError"));
	return new Promise((resolve, reject) => {
		const onAbort = () => reject(new DOMException("已中止请求", "AbortError"));
		signal.addEventListener("abort", onAbort, { once: true });
		Promise.resolve(promise).then(
			val => { signal.removeEventListener("abort", onAbort); resolve(val); },
			err => { signal.removeEventListener("abort", onAbort); reject(err); }
		);
	});
}

function isStyledFontFace(f) {
	return Boolean(f?.bold || f?.italic || /\b(bold|italic|oblique|black|heavy|thin|light|medium|semibold|demibold|extrabold|ultralight)\b/i.test(String(f?.style || "")));
}

function findFontChoice(fonts, requested, allowFallback = true) {
	const enabled = (fonts || []).filter(f => f && !f.disabled);
	if (!enabled.length) return null;
	const q = normFontKey(requested);
	if (!q) return null;
	const ordered = [
		...enabled.filter(f => !isStyledFontFace(f)),
		...enabled.filter(f => isStyledFontFace(f)),
	];
	const matchAliases = aliases => {
		for (const alias of aliases) {
			const ak = normFontKey(alias);
			const exact = ordered.find(f => fontChoiceKeys(f).includes(ak));
			if (exact) return exact;
		}
		for (const alias of aliases) {
			const ak = normFontKey(alias);
			const partial = ordered.find(f => fontChoiceKeys(f).some(k => k.includes(ak)));
			if (partial) return partial;
		}
		return null;
	};
	for (const f of ordered) {
		if (fontChoiceKeys(f).includes(q)) return f;
	}
	const group = findFontGroup(q);
	if (group) {
		const hit = matchAliases(group.aliases);
		if (hit) return hit;
	}
	const partial = ordered.find(f => fontChoiceKeys(f).some(k => k.includes(q) || q.includes(k)));
	if (partial) return partial;
	if (allowFallback && group?.fallback?.length) {
		for (const fbID of group.fallback) {
			const fbGroup = FONT_GROUP_MAP.get(fbID);
			if (!fbGroup) continue;
			const fb = matchAliases(fbGroup.aliases);
			if (fb) return fb;
		}
	}
	return null;
}

function pickPromptFontNames(fonts, limit = 16) {
	const enabled = (fonts || []).filter(f => f && !f.disabled);
	const ordered = [
		...enabled.filter(f => !isStyledFontFace(f)),
		...enabled.filter(f => isStyledFontFace(f)),
	];
	const seen = new Set();
	const embedded = [];
	const ranked = Array.from({ length: FONT_GROUPS.length }, () => []);
	const rest = [];
	for (const f of ordered) {
		const label = fontChoiceLabel(f);
		if (!label || seen.has(label)) continue;
		seen.add(label);
		if (f.embedded) {
			embedded.push(label);
			continue;
		}
		const keys = fontChoiceKeys(f);
		let matchedIdx = -1;
		for (const k of keys) {
			const g = findFontGroup(k);
			if (g) {
				matchedIdx = FONT_GROUPS.indexOf(g);
				break;
			}
		}
		if (matchedIdx >= 0) ranked[matchedIdx].push(label);
		else rest.push(label);
	}
	return [...ranked.flat(), ...rest, ...embedded].slice(0, limit);
}

function serializeOutlines(items, depth = 0, limit = { count: 0, truncated: false }) {
	if (!Array.isArray(items) || depth > 12) return [];
	const out = [];
	for (let i = 0; i < items.length; i++) {
		if (limit.count >= MAX_OUTLINE_NODES) {
			limit.truncated = true;
			break;
		}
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

function parsePositiveInt(val) {
	const n = Number(val);
	return Number.isFinite(n) && n > 0 ? Math.trunc(n) : 0;
}

function parseFiniteInt(val, fallback) {
	if (val === undefined || val === null || typeof val === "boolean") return fallback;
	if (typeof val === "string" && !val.trim()) return fallback;
	const n = Number(val);
	return Number.isFinite(n) ? Math.trunc(n) : fallback;
}

function extractModelLimits(protocol, raw) {
	if (!raw || typeof raw !== "object") return { inputLimit: 0, totalContext: 0, outputLimit: 0 };
	if (protocol === "gemini") {
		return {
			inputLimit: parsePositiveInt(raw.inputTokenLimit),
			totalContext: 0,
			outputLimit: parsePositiveInt(raw.outputTokenLimit),
		};
	}
	return {
		inputLimit: 0,
		totalContext: parsePositiveInt(raw.context_window) || parsePositiveInt(raw.meta?.n_ctx),
		outputLimit: parsePositiveInt(raw.max_output_tokens),
	};
}

function isModelContextAllowed(limits) {
	const declared = parsePositiveInt(limits?.inputLimit) || parsePositiveInt(limits?.totalContext);
	return declared === 0 || declared >= DEFAULT_CONTEXT_TOKENS;
}

function computeModelBudget(limits) {
	const inputLimit = parsePositiveInt(limits?.inputLimit);
	const totalContext = parsePositiveInt(limits?.totalContext);
	const outputLimit = parsePositiveInt(limits?.outputLimit);
	let requestMaxOutput = outputLimit > 0 ? Math.min(outputLimit, MAX_REQUEST_OUTPUT_TOKENS) : DEFAULT_OUTPUT_TOKENS;
	let effectiveInput;
	if (inputLimit > 0) {
		effectiveInput = inputLimit;
		if (inputLimit < requestMaxOutput) {
			requestMaxOutput = Math.min(requestMaxOutput, Math.max(1024, Math.floor(inputLimit * 0.5)));
		}
	} else {
		const total = totalContext > 0 ? totalContext : DEFAULT_CONTEXT_TOKENS;
		if (totalContext > 0) {
			requestMaxOutput = Math.min(requestMaxOutput, MAX_REQUEST_OUTPUT_TOKENS, Math.max(1024, Math.floor(total * 0.35)));
		}
		const outputReserve = totalContext > 0 ? requestMaxOutput : Math.min(requestMaxOutput, Math.floor(total * 0.2), 32768);
		effectiveInput = Math.min(total, Math.max(2048, total - outputReserve));
		if (effectiveInput + requestMaxOutput > total) {
			requestMaxOutput = Math.max(256, total - effectiveInput);
		}
	}
	const compactTriggerTokens = Math.max(1024, Math.floor(effectiveInput * 0.72));
	const stepToolTokens = Math.min(MAX_STEP_TOOL_TOKENS, Math.max(1000, Math.floor(effectiveInput * 0.25)));
	const singleToolTokens = Math.min(MAX_SINGLE_TOOL_TOKENS, Math.max(600, Math.floor(effectiveInput * 0.14)));
	const foldToolTokens = Math.min(MAX_FOLD_TOOL_TOKENS, Math.max(400, Math.floor(singleToolTokens * 0.08)));
	return {
		inputLimit,
		totalContext,
		outputLimit,
		requestMaxOutput,
		effectiveInput,
		compactTriggerTokens,
		stepToolTokens,
		singleToolTokens,
		foldToolTokens,
	};
}

function parseOverflowContextLimit(err) {
	const msg = String(err?.message || err || "");
	const patterns = [
		/(?:maximum context length|context[_ -]?length|context window|token limit)[^0-9]{0,24}(\d{4,7})/i,
		/(?:max(?:imum)?(?: input)? tokens?)[^0-9]{0,24}(\d{4,7})/i,
		/exceeds?[^0-9]{0,32}(\d{4,7})\s*tokens?/i,
		/limit(?: of)?\s*(\d{4,7})\s*tokens?/i,
	];
	for (const re of patterns) {
		const m = msg.match(re);
		const n = parsePositiveInt(m?.[1]);
		if (n >= 4096) return n;
	}
	return 0;
}

function safeCharBoundary(text, pos) {
	let idx = Math.max(0, Math.min(text.length, Math.trunc(pos)));
	if (idx > 0 && idx < text.length) {
		const prev = text.charCodeAt(idx - 1);
		const cur = text.charCodeAt(idx);
		if (prev >= 0xD800 && prev <= 0xDBFF && cur >= 0xDC00 && cur <= 0xDFFF) idx--;
	}
	return idx;
}

function sliceEndByTokens(text, start, maxTokens) {
	const s = String(text || "");
	const from = safeCharBoundary(s, start);
	if (from >= s.length) return s.length;
	const budget = Math.max(1, Number(maxTokens) || 1);
	let tokens = 0;
	let i = from;
	while (i < s.length) {
		const code = s.charCodeAt(i);
		const step = code >= 0xD800 && code <= 0xDBFF && i + 1 < s.length ? 2 : 1;
		const cost = code > 127 ? 0.65 : 0.28;
		if (tokens + cost > budget && i > from) break;
		tokens += cost;
		i += step;
	}
	let end = safeCharBoundary(s, i);
	if (end < s.length) {
		const span = end - from;
		const searchFrom = from + Math.floor(span * 0.85);
		const nl = s.lastIndexOf("\n", end - 1);
		if (nl >= searchFrom && nl > from) end = safeCharBoundary(s, nl + 1);
	}
	if (end <= from) {
		const code = s.charCodeAt(from);
		end = Math.min(s.length, from + (code >= 0xD800 && code <= 0xDBFF ? 2 : 1));
	}
	return end;
}

function createContentStore() {
	const items = new Map();
	let seq = 0;
	let totalChars = 0;
	const pickEvictKey = preserveId => {
		let fallback = "";
		for (const [k, v] of items.entries()) {
			if (k === preserveId) continue;
			if (v.kind !== "input") return k;
			if (!fallback) fallback = k;
		}
		return fallback;
	};
	const evict = preserveId => {
		while (items.size > CONTENT_STORE_MAX_ITEMS || totalChars > CONTENT_STORE_MAX_CHARS) {
			const victimKey = pickEvictKey(preserveId);
			if (!victimKey) break;
			const old = items.get(victimKey);
			items.delete(victimKey);
			totalChars -= old?.totalChars || 0;
		}
	};
	return {
		put(kind, source, rawText) {
			const raw = String(rawText ?? "");
			let stored = raw;
			let clipped = false;
			if (raw.length > CONTENT_STORE_MAX_ENTRY_CHARS) {
				stored = raw.slice(0, safeCharBoundary(raw, CONTENT_STORE_MAX_ENTRY_CHARS));
				clipped = true;
			}
			const id = `${kind}_${++seq}`;
			const entry = {
				id,
				kind,
				source: String(source || kind),
				text: stored,
				totalChars: stored.length,
				originalChars: raw.length,
				clipped,
			};
			items.set(id, entry);
			totalChars += entry.totalChars;
			evict(id);
			return entry;
		},
		get(id) {
			const key = String(id || "").trim();
			if (!key || !items.has(key)) return null;
			const entry = items.get(key);
			items.delete(key);
			items.set(key, entry);
			return entry;
		},
		listSummary(limit = 8) {
			const arr = [...items.values()];
			const slice = arr.length > limit ? arr.slice(-limit) : arr;
			return slice.map(it => `${it.id}(${it.source},${it.totalChars}字)`);
		},
		clear() {
			items.clear();
			totalChars = 0;
		},
	};
}

function prepareUserTurnContent(userText, budget, store) {
	const raw = String(userText || "");
	const limitTokens = Math.max(1000, budget?.singleToolTokens || 12000);
	if (!raw || estimateTokens(raw) <= limitTokens || !store) {
		return { text: raw, contentId: "", truncated: false };
	}
	const entry = store.put("input", "user", raw);
	const end = sliceEndByTokens(entry.text, 0, Math.max(600, limitTokens - 220));
	const head = entry.text.slice(0, end);
	const remain = Math.max(0, entry.totalChars - end);
	const clipNote = entry.clipped ? `（原始${entry.originalChars}字符，已缓存前${entry.totalChars}字符）` : "";
	const tail = `[长输入已缓存为${entry.id}：共${entry.totalChars}字符${clipNote}，以上为第0-${end}字符，剩余${remain}字符。如需查看其余内容或定位细节，请调用read_content(id="${entry.id}", offset=${end})或传query检索。]`;
	return { text: `${head}\n\n${tail}`, contentId: entry.id, truncated: true };
}

function packStepToolOutputs(rawEntries, budget, store) {
	if (!Array.isArray(rawEntries) || !rawEntries.length) return [];
	const singleCap = Math.max(600, budget?.singleToolTokens || 12000);
	const stepCap = Math.max(singleCap, budget?.stepToolTokens || 24000);
	const prepared = rawEntries.map(entry => {
		const rawText = typeof entry.outputObj === "string" ? entry.outputObj : JSON.stringify(entry.outputObj);
		const rawTokens = estimateTokens(rawText);
		const passthrough = Boolean(entry.passthrough);
		return { entry, rawText, rawTokens, passthrough, cap: Math.min(rawTokens, singleCap) };
	});
	let totalPlanned = 0;
	for (const p of prepared) totalPlanned += p.cap;
	if (totalPlanned > stepCap) {
		let remainingBudget = stepCap;
		let active = prepared.slice();
		while (active.length) {
			const share = remainingBudget / active.length;
			const next = [];
			let locked = false;
			for (const p of active) {
				if (p.cap <= share) {
					remainingBudget -= p.cap;
					locked = true;
				} else {
					next.push(p);
				}
			}
			if (!locked) {
				const base = Math.max(0, Math.floor(remainingBudget / active.length));
				let extra = Math.max(0, Math.floor(remainingBudget) - base * active.length);
				for (const p of active) {
					p.cap = base + (extra > 0 ? 1 : 0);
					if (extra > 0) extra--;
				}
				break;
			}
			active = next;
		}
	}
	const fitSerialized = (sourceText, buildText, cap) => {
		const emptyText = buildText(0);
		const overhead = estimateTokens(emptyText);
		if (overhead >= cap || !sourceText.length) return emptyText;
		let end = sliceEndByTokens(sourceText, 0, cap - overhead);
		let text = buildText(end);
		let actual = estimateTokens(text);
		if (actual > cap && end > 0) {
			const used = Math.max(1, actual - overhead);
			const target = Math.max(0, cap - overhead);
			end = safeCharBoundary(sourceText, Math.floor(end * (target / used) * 0.95));
			text = buildText(end);
			actual = estimateTokens(text);
			while (actual > cap && end > 0) {
				end = safeCharBoundary(sourceText, Math.floor(end * 0.8));
				text = buildText(end);
				actual = estimateTokens(text);
			}
		}
		return text;
	};
	return prepared.map(({ entry, rawText, rawTokens, passthrough, cap }) => {
		if (rawTokens > cap) {
			const obj = entry.outputObj && typeof entry.outputObj === "object" ? entry.outputObj : null;
			if (passthrough && obj && typeof obj.content === "string" && Array.isArray(obj.returnedRange)) {
				const baseStart = Number(obj.returnedRange[0]) || 0;
				const totalChars = Number(obj.totalChars) || (baseStart + obj.content.length);
				const text = fitSerialized(obj.content, localEnd => {
					const nextOffset = baseStart + localEnd;
					return JSON.stringify({
						...obj,
						returnedRange: [baseStart, nextOffset],
						nextOffset,
						remainingChars: Math.max(0, totalChars - nextOffset),
						hasMore: nextOffset < totalChars,
						content: obj.content.slice(0, localEnd),
					});
				}, cap);
				return { tc: entry.tc, text, imageBase64: entry.imageBase64 || "", imageMime: entry.imageMime || "image/png", isError: Boolean(entry.isError) };
			}
			if (passthrough && obj && Array.isArray(obj.matches) && obj.matches.length > 0) {
				const allMatches = obj.matches;
				const buildMatches = count => {
					const kept = allMatches.slice(0, count);
					const cut = allMatches[count];
					const cutOffset = parseFiniteInt(cut?.offset, NaN);
					const narrowed = {
						...obj,
						matchCount: kept.length,
						hasMoreMatches: count < allMatches.length || Boolean(obj.hasMoreMatches),
						matches: kept,
					};
					if (count < allMatches.length && Number.isFinite(cutOffset)) narrowed.nextSearchOffset = cutOffset;
					return JSON.stringify(narrowed);
				};
				let used = estimateTokens(buildMatches(0));
				let count = 0;
				while (count < allMatches.length) {
					const itemCost = estimateTokens(JSON.stringify(allMatches[count])) + 0.28;
					if (used + itemCost > cap) break;
					used += itemCost;
					count++;
				}
				let text = buildMatches(count);
				while (count > 0 && estimateTokens(text) > cap) {
					count--;
					text = buildMatches(count);
				}
				return { tc: entry.tc, text, imageBase64: entry.imageBase64 || "", imageMime: entry.imageMime || "image/png", isError: Boolean(entry.isError) };
			}
			const existingId = passthrough && typeof obj?.contentId === "string" ? obj.contentId.trim() : "";
			const stored = !existingId && store ? store.put("out", entry.tc?.name || "tool", rawText) : null;
			const contentId = existingId || stored?.id || "";
			const sourceText = stored ? stored.text : rawText;
			const text = fitSerialized(sourceText, end => JSON.stringify({
				truncated: true,
				...(contentId ? { contentId } : {}),
				tool: entry.tc?.name || "",
				totalChars: sourceText.length,
				...(stored?.clipped ? { originalChars: stored.originalChars, storageClipped: true } : {}),
				returnedRange: [0, end],
				nextOffset: end,
				remainingChars: Math.max(0, sourceText.length - end),
				hasMore: end < sourceText.length,
				content: sourceText.slice(0, end),
				hint: contentId
					? `输出已完整缓存为${contentId}，可调用read_content(id="${contentId}", offset=${end})续读，或传query快速检索。`
					: "工具输出已截断，请改用分页或缩小范围查询。",
			}), cap);
			return { tc: entry.tc, text, imageBase64: entry.imageBase64 || "", imageMime: entry.imageMime || "image/png", isError: Boolean(entry.isError) };
		}
		return { tc: entry.tc, text: rawText, imageBase64: entry.imageBase64 || "", imageMime: entry.imageMime || "image/png", isError: Boolean(entry.isError) };
	});
}

function foldToolTextForHistory(text, budget, store) {
	const raw = String(text || "");
	const foldLimit = Math.max(400, budget?.foldToolTokens || 1000);
	if (estimateTokens(raw) <= foldLimit) return raw;
	let existingId = "";
	let totalChars = raw.length;
	if (store && raw.includes('"contentId"')) {
		try {
			const parsed = JSON.parse(raw);
			const cid = typeof parsed?.contentId === "string" ? parsed.contentId.trim() : "";
			const hit = cid ? store.get(cid) : null;
			if (hit) {
				existingId = hit.id;
				totalChars = hit.totalChars;
			}
		} catch {}
	}
	let contentId = existingId;
	if (!contentId && store) {
		const stored = store.put("fold", "tool", raw);
		contentId = stored.id;
		totalChars = stored.totalChars;
	}
	const previewEnd = sliceEndByTokens(raw, 0, Math.max(160, Math.floor(foldLimit * 0.45)));
	const preview = raw.slice(0, previewEnd);
	if (contentId) {
		return JSON.stringify({
			folded: true,
			contentId,
			totalChars,
			preview,
			hint: `历史输出已折叠并保留在${contentId}，如需回看请调用read_content(id="${contentId}")。`,
		});
	}
	return `${preview}...(已省略${raw.length - preview.length}字)`;
}

function summarizePageSizes(docOrPages) {
	const doc = docOrPages && !Array.isArray(docOrPages) ? docOrPages : null;
	if (doc?.defaultPageSize && doc._pageOverrideMap instanceof Map && doc.pageCount > 0 && (!Array.isArray(doc.pages) || doc.pageCount > 4096)) {
		const count = doc.pageCount;
		const baseW = doc.defaultPageSize.width || 210;
		const baseH = doc.defaultPageSize.height || 297;
		const diffs = [];
		for (const [idx, ov] of doc._pageOverrideMap.entries()) {
			if (!Number.isInteger(idx) || idx < 0 || idx >= count || !ov) continue;
			const w = ov.width ?? baseW;
			const h = ov.height ?? baseH;
			if (w !== baseW || h !== baseH) diffs.push({ idx, w, h });
		}
		if (!diffs.length) {
			return [{ pages: count === 1 ? "1" : `1-${count}`, width: baseW, height: baseH }];
		}
		diffs.sort((a, b) => a.idx - b.idx);
		const out = [];
		const pushRun = (from, to, w, h) => {
			if (from > to) return;
			const prev = out[out.length - 1];
			if (prev && prev.width === w && prev.height === h && prev._end + 1 === from) {
				prev._end = to;
				prev.pages = prev._start === to ? String(to) : `${prev._start}-${to}`;
			} else {
				out.push({ _start: from, _end: to, pages: from === to ? String(from) : `${from}-${to}`, width: w, height: h });
			}
		};
		let cursor = 0;
		for (const { idx, w, h } of diffs) {
			if (idx > cursor) pushRun(cursor + 1, idx, baseW, baseH);
			pushRun(idx + 1, idx + 1, w, h);
			cursor = idx + 1;
		}
		if (cursor < count) pushRun(cursor + 1, count, baseW, baseH);
		return out.map(({ pages, width, height }) => ({ pages, width, height }));
	}
	const list = Array.isArray(docOrPages) ? docOrPages : Array.isArray(doc?.pages) ? doc.pages : [];
	if (!list.length) return [];
	const out = [];
	let start = 1;
	let curW = list[0]?.width;
	let curH = list[0]?.height;
	for (let i = 1; i <= list.length; i++) {
		const p = list[i];
		if (!p || p.width !== curW || p.height !== curH) {
			const end = i;
			out.push({ pages: start === end ? String(start) : `${start}-${end}`, width: curW, height: curH });
			if (p) {
				start = i + 1;
				curW = p.width;
				curH = p.height;
			}
		}
	}
	return out;
}

function invoiceSourceSame(a, b) {
	return Boolean(a && b && a.kind === b.kind && (a.id || "") === (b.id || "") && (a.fileLoc || "") === (b.fileLoc || "") && (a.nodePath || "") === (b.nodePath || ""));
}

function resolveInvoiceTarget(invoices, targetPos) {
	const invoice = invoices[targetPos];
	const source = Array.isArray(invoice?.sources) && invoice.sources.length ? invoice.sources[0] : null;
	if (!source?.kind) return null;
	let sourceIndex = 0;
	for (let i = 0; i < targetPos; i++) {
		if (invoiceSourceSame(invoices[i]?.sources?.[0], source)) sourceIndex++;
	}
	return { invoice, source, sourceIndex };
}

function trimInvoiceParty(party) {
	if (!party || typeof party !== "object") return null;
	const out = {};
	let count = 0;
	for (const k of ["name", "taxId", "address", "phone", "bank", "account"]) {
		const v = typeof party[k] === "string" ? party[k].trim() : "";
		if (v) {
			out[k] = v;
			count++;
		}
	}
	return count ? out : null;
}

function formatInvoiceBinding(binding) {
	const out = {
		field: String(binding?.field || ""),
		page: (Number(binding?.pageIndex) || 0) + 1,
		objectID: String(binding?.objectId || ""),
	};
	if (Number.isInteger(binding?.item) && binding.item >= 0) out.item = binding.item;
	return out;
}

function normalizeInvoiceBindings(rawList, pageCount) {
	if (!Array.isArray(rawList)) return [];
	const out = [];
	for (const b of rawList) {
		if (!b || typeof b !== "object") continue;
		const field = String(b.field || "").trim();
		const objectId = String(b.objectID ?? b.objectId ?? "").trim();
		if (!field || !objectId) throw new Error("票面绑定项缺少field或objectID");
		const item = parseFiniteInt(b.item, -1);
		const parsedPage = parseFiniteInt(b.page, NaN);
		const pageIndex = Number.isFinite(parsedPage)
			? clampPage(parsedPage, pageCount, 1) - 1
			: Math.max(0, Math.min(Math.max(0, (Number(pageCount) || 1) - 1), parseFiniteInt(b.pageIndex, 0)));
		out.push({ field, item, pageIndex, objectId });
	}
	return out;
}

function mergeInvoiceBindings(existing, incoming, overwrite = true) {
	let result = Array.isArray(existing) ? existing.map(b => ({ field: b.field, item: Number.isInteger(b.item) ? b.item : -1, pageIndex: Number(b.pageIndex) || 0, objectId: String(b.objectId || "") })) : [];
	for (const b of incoming) {
		if (overwrite) {
			result = result.filter(cur => !(cur.field === b.field && cur.item === b.item) && !(cur.pageIndex === b.pageIndex && cur.objectId === b.objectId));
			result.push(b);
		} else if (!result.some(cur => (cur.field === b.field && cur.item === b.item) || (cur.pageIndex === b.pageIndex && cur.objectId === b.objectId))) {
			result.push(b);
		}
	}
	return result;
}

function summarizeInvoice(inv, invoiceIndex, detail, opts = {}) {
	const itemsOffset = Math.max(0, Math.trunc(Number(opts.itemsOffset) || 0));
	const itemsLimit = Math.max(1, Math.min(50, Math.trunc(Number(opts.itemsLimit) || 20)));
	const includeFacts = Boolean(opts.includeFacts);
	const factsOffset = Math.max(0, Math.trunc(Number(opts.factsOffset) || 0));
	const factsLimit = Math.max(1, Math.min(100, Math.trunc(Number(opts.factsLimit) || 40)));
	const out = { invoiceIndex, kind: inv.kind || "", standard: inv.standard || "", version: inv.version || "" };
	const scalarVals = new Set();
	for (const k of ["number", "code", "date", "currency", "status", "amount", "taxAmount", "totalAmount", "remarks"]) {
		const v = typeof inv[k] === "string" ? inv[k].trim() : "";
		if (v) {
			out[k] = v;
			scalarVals.add(v);
		}
	}
	const buyer = trimInvoiceParty(inv.buyer);
	if (buyer) {
		out.buyer = buyer;
		for (const v of Object.values(buyer)) scalarVals.add(v);
	}
	const seller = trimInvoiceParty(inv.seller);
	if (seller) {
		out.seller = seller;
		for (const v of Object.values(seller)) scalarVals.add(v);
	}
	if (detail?.capabilities) {
		const c = detail.capabilities;
		out.capabilities = {
			edit: Boolean(c.edit),
			items: Boolean(c.items),
			bind: Boolean(c.bind),
			generate: Boolean(c.generate),
			sync: Boolean(c.sync),
		};
	}
	if (Array.isArray(detail?.bindings)) {
		out.bindingsCount = detail.bindings.length;
		if (detail.bindings.length) {
			out.bindings = detail.bindings.slice(0, 40).map(formatInvoiceBinding);
			if (detail.bindings.length > 40) out.bindingsHasMore = true;
		}
	}
	const rawItems = Array.isArray(inv.items) ? inv.items : [];
	const itemFieldPaths = new Set();
	for (const it of rawItems) {
		if (!Array.isArray(it?.fields)) continue;
		for (const f of it.fields) {
			if (f?.source?.nodePath) itemFieldPaths.add(f.source.nodePath);
		}
	}
	out.itemsTotal = rawItems.length;
	if (rawItems.length) {
		const slice = rawItems.slice(itemsOffset, itemsOffset + itemsLimit);
		out.items = slice.map((it, offset) => {
			const row = { index: itemsOffset + offset };
			let stdCount = 0;
			for (const k of ["name", "specification", "unit", "quantity", "unitPrice", "amount", "taxRate", "taxAmount"]) {
				const v = typeof it?.[k] === "string" ? it[k].trim() : "";
				if (v) {
					row[k] = v;
					stdCount++;
				}
			}
			if (!stdCount && Array.isArray(it?.fields)) {
				const extra = [];
				for (let j = 0; j < it.fields.length && extra.length < 16; j++) {
					const f = it.fields[j];
					const val = typeof f?.value === "string" ? f.value.trim() : "";
					if (!val) continue;
					const entry = { field: `items.fields.${j}`, name: f.name || "", value: val.slice(0, 160) };
					if (f.source?.nodePath) entry.nodePath = f.source.nodePath;
					extra.push(entry);
				}
				if (extra.length) row.fields = extra;
			}
			return row;
		});
		if (itemsOffset > 0) out.itemsOffset = itemsOffset;
		if (itemsOffset + slice.length < rawItems.length) out.itemsHasMore = true;
	}
	const rawFacts = Array.isArray(inv.facts) ? inv.facts : [];
	out.factsCount = rawFacts.length;
	if (includeFacts) {
		const slice = rawFacts.slice(factsOffset, factsOffset + factsLimit);
		out.facts = slice.map((f, offset) => {
			const idx = factsOffset + offset;
			const entry = { field: `facts.${idx}`, name: f?.name || "", value: typeof f?.value === "string" ? f.value.trim().slice(0, 300) : "" };
			if (f?.nil) entry.nil = true;
			if (f?.source?.nodePath) entry.nodePath = f.source.nodePath;
			return entry;
		});
		if (factsOffset > 0) out.factsOffset = factsOffset;
		if (factsOffset + slice.length < rawFacts.length) out.factsHasMore = true;
	} else if (rawFacts.length) {
		const extraFields = [];
		for (let idx = 0; idx < rawFacts.length && extraFields.length < 24; idx++) {
			const f = rawFacts[idx];
			const path = f?.source?.nodePath || "";
			if (path && itemFieldPaths.has(path)) continue;
			const val = typeof f?.value === "string" ? f.value.trim() : "";
			if (!val || val.length > 120 || scalarVals.has(val)) continue;
			const entry = { field: `facts.${idx}`, name: f?.name || "", value: val };
			if (path) entry.nodePath = path;
			extraFields.push(entry);
		}
		if (extraFields.length) out.extraFields = extraFields;
	}
	return out;
}

function formatPageScope(raw, total) {
	const s = String(raw || "").trim();
	if (!s) return `共${total || 1}页`;
	const body = s.replace(/^第/, "").replace(/页$/, "");
	return body ? `第${body}页` : `共${total || 1}页`;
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

async function bytesToBase64Async(input, mime = "application/octet-stream") {
	if (!input) return "";
	const isBlob = input instanceof Blob;
	if (!isBlob) {
		const arr = input instanceof Uint8Array ? input : ArrayBuffer.isView(input) ? new Uint8Array(input.buffer, input.byteOffset, input.byteLength) : new Uint8Array(input);
		if (!arr.byteLength) return "";
		if (arr.byteLength < AI_BASE64_ASYNC_THRESHOLD) return bytesToBase64(arr);
		if (typeof FileReader !== "function") return bytesToBase64(arr);
		const blob = new Blob([arr], { type: mime });
		return await new Promise((resolve, reject) => {
			const reader = new FileReader();
			reader.onload = () => {
				const raw = typeof reader.result === "string" ? reader.result : "";
				const cut = raw.indexOf(",");
				resolve(cut >= 0 ? raw.slice(cut + 1) : raw);
			};
			reader.onerror = () => reject(reader.error || new Error("附件编码失败"));
			reader.readAsDataURL(blob);
		});
	}
	if (!input.size) return "";
	if (typeof FileReader !== "function") return bytesToBase64(new Uint8Array(await input.arrayBuffer()));
	return await new Promise((resolve, reject) => {
		const reader = new FileReader();
		reader.onload = () => {
			const raw = typeof reader.result === "string" ? reader.result : "";
			const cut = raw.indexOf(",");
			resolve(cut >= 0 ? raw.slice(cut + 1) : raw);
		};
		reader.onerror = () => reject(reader.error || new Error("附件编码失败"));
		reader.readAsDataURL(input);
	});
}

function isSupportedImageFile(file) {
	if (!file || typeof file.size !== "number" || file.size <= 0 || file.size > MAX_IMAGE_FILE_BYTES) return false;
	const t = String(file.type || "").toLowerCase();
	if (t === "image/png" || t === "image/jpeg" || t === "image/gif" || t === "image/webp" || t === "image/bmp") return true;
	return !t && IMAGE_FILE_EXT_RE.test(String(file.name || ""));
}

async function encodeImageBlob(source, w, h, outMime, quality) {
	if (typeof OffscreenCanvas === "function" && typeof OffscreenCanvas.prototype.convertToBlob === "function") {
		try {
			const canvas = new OffscreenCanvas(w, h);
			const c2d = canvas.getContext("2d");
			if (c2d) {
				if (outMime === "image/jpeg") {
					c2d.fillStyle = "#ffffff";
					c2d.fillRect(0, 0, w, h);
				}
				c2d.drawImage(source, 0, 0, w, h);
				return await canvas.convertToBlob({ type: outMime, quality });
			}
		} catch {}
	}
	return await new Promise((resolve, reject) => {
		const canvas = document.createElement("canvas");
		canvas.width = w;
		canvas.height = h;
		const c2d = canvas.getContext("2d");
		if (outMime === "image/jpeg") {
			c2d.fillStyle = "#ffffff";
			c2d.fillRect(0, 0, w, h);
		}
		c2d.drawImage(source, 0, 0, w, h);
		canvas.toBlob(b => b ? resolve(b) : reject(new Error("图片编码失败")), outMime, quality);
	});
}

async function resolveAttachmentVisionBase64(att) {
	if (!att) return "";
	if (att.visionBase64) return att.visionBase64;
	if (att.visionBlob instanceof Blob) {
		return await bytesToBase64Async(att.visionBlob, att.visionMime || "image/jpeg");
	}
	if (att.bytes?.byteLength) {
		return await bytesToBase64Async(att.bytes, att.visionMime || "image/jpeg");
	}
	return "";
}

function revokeAttachmentThumbURL(att) {
	if (!att?.thumbIsObjectURL || typeof att.thumbURL !== "string" || !att.thumbURL.startsWith("blob:")) return;
	try { URL.revokeObjectURL(att.thumbURL); } catch {}
	att.thumbIsObjectURL = false;
	att.thumbURL = "";
}

async function prepareAttachmentImage(file) {
	let bitmap = null;
	let fallbackURL = "";
	let source = null;
	try {
		if (typeof createImageBitmap === "function") {
			try {
				bitmap = await createImageBitmap(file);
				source = bitmap;
			} catch {}
		}
		if (!source) {
			fallbackURL = URL.createObjectURL(file);
			source = await new Promise((resolve, reject) => {
				const el = new Image();
				el.onload = () => resolve(el);
				el.onerror = () => reject(new Error("图片读取失败"));
				el.src = fallbackURL;
			});
		}
		const width = source.naturalWidth || source.width || 0;
		const height = source.naturalHeight || source.height || 0;
		if (!width || !height) throw new Error("图片尺寸无效");
		const rawType = String(file.type || "").toLowerCase();
		let mime = rawType === "image/jpeg" ? "image/jpeg" : rawType === "image/png" ? "image/png" : "";
		let bytes;
		if (mime) {
			bytes = new Uint8Array(await file.arrayBuffer());
		} else {
			mime = "image/png";
			const pngBlob = await encodeImageBlob(source, width, height, "image/png");
			bytes = new Uint8Array(await pngBlob.arrayBuffer());
		}
		let visionMime = mime;
		let visionBlob = null;
		const maxSide = Math.max(width, height);
		if (maxSide > VISION_IMAGE_MAX_DIM || bytes.length > 2 * 1024 * 1024) {
			const scale = maxSide > VISION_IMAGE_MAX_DIM ? VISION_IMAGE_MAX_DIM / maxSide : 1;
			const vw = Math.max(1, Math.round(width * scale));
			const vh = Math.max(1, Math.round(height * scale));
			visionMime = "image/jpeg";
			visionBlob = await encodeImageBlob(source, vw, vh, "image/jpeg", 0.85);
		}
		const thumbScale = Math.min(1, THUMB_IMAGE_MAX_DIM / maxSide);
		const tw = Math.max(1, Math.round(width * thumbScale));
		const th = Math.max(1, Math.round(height * thumbScale));
		const thumbBlob = await encodeImageBlob(source, tw, th, "image/jpeg", 0.78);
		const thumbURL = URL.createObjectURL(thumbBlob);
		return { name: String(file.name || ""), mime, bytes, byteLength: bytes.byteLength, width, height, visionMime, visionBlob, visionBase64: "", thumbURL, thumbIsObjectURL: true };
	} finally {
		if (bitmap) {
			try { bitmap.close(); } catch {}
		}
		if (fallbackURL) URL.revokeObjectURL(fallbackURL);
	}
}

function roundMM(v) {
	const n = Number(v);
	return Number.isFinite(n) ? Math.round(n * 100) / 100 : 0;
}

function finiteCoord(v, fallback) {
	if (v === undefined || v === null || v === "") return fallback;
	const n = Number(v);
	return Number.isFinite(n) ? n : fallback;
}

function normalizeModelText(raw) {
	if (typeof raw !== "string") return "";
	if (!raw.includes("\\n") || /^[A-Za-z]:\\/.test(raw)) return raw;
	return raw.replace(/\\r\\n/g, "\n").replace(/(?<!\\)\\n/g, "\n");
}

function parseSVGDim(raw) {
	const m = String(raw || "").trim().match(/^(\d+(?:\.\d+)?)/);
	return m ? Number(m[1]) : 0;
}

function sanitizeSVG(raw) {
	const src = String(raw || "").trim();
	const start = src.indexOf("<svg");
	const end = src.lastIndexOf("</svg>");
	if (start < 0 || end < start) throw new Error("SVG内容无效");
	const xml = src.slice(start, end + 6);
	const doc = new DOMParser().parseFromString(xml, "image/svg+xml");
	if (doc.querySelector("parsererror")) throw new Error("SVG解析失败");
	const root = doc.documentElement;
	if (!root || root.localName.toLowerCase() !== "svg") throw new Error("SVG根节点无效");
	if (!root.getAttribute("xmlns")) root.setAttribute("xmlns", "http://www.w3.org/2000/svg");
	const cleanNode = node => {
		for (const child of [...node.childNodes]) {
			if (child.nodeType === Node.COMMENT_NODE || child.nodeType === Node.PROCESSING_INSTRUCTION_NODE) {
				child.remove();
				continue;
			}
			if (child.nodeType !== Node.ELEMENT_NODE) continue;
			const tag = child.localName.toLowerCase();
			if (!SVG_ALLOWED_TAGS.has(tag)) {
				child.remove();
				continue;
			}
			if (tag === "style") {
				const css = String(child.textContent || "");
				if (/@import|url\s*\(\s*['"]?\s*(?:https?:|data:|\/\/)|javascript:|expression\s*\(/i.test(css)) {
					child.remove();
					continue;
				}
			}
			for (const attr of [...child.attributes]) {
				const name = attr.name.toLowerCase();
				const val = String(attr.value || "").trim();
				if (name.startsWith("on") || name === "srcdoc") {
					child.removeAttribute(attr.name);
					continue;
				}
				if (name === "href" || name === "xlink:href") {
					if (!val.startsWith("#")) child.removeAttribute(attr.name);
					continue;
				}
				if (/javascript:|vbscript:|data:/i.test(val)) {
					child.removeAttribute(attr.name);
					continue;
				}
				if (/url\s*\(/i.test(val)) {
					const refs = val.match(/url\s*\([^)]*\)/gi) || [];
					if (!refs.length || refs.some(ref => !/^url\s*\(\s*['"]?#[^'")]+['"]?\s*\)$/i.test(ref))) {
						child.removeAttribute(attr.name);
					}
				}
			}
			cleanNode(child);
		}
	};
	for (const attr of [...root.attributes]) {
		const name = attr.name.toLowerCase();
		const val = String(attr.value || "").trim();
		if (name.startsWith("on") || /javascript:|vbscript:|data:/i.test(val)) root.removeAttribute(attr.name);
	}
	cleanNode(root);
	let vw = 0;
	let vh = 0;
	const vb = String(root.getAttribute("viewBox") || "").trim().split(/[\s,]+/).map(Number);
	if (vb.length === 4 && vb[2] > 0 && vb[3] > 0) {
		vw = vb[2];
		vh = vb[3];
	} else {
		vw = parseSVGDim(root.getAttribute("width")) || 800;
		vh = parseSVGDim(root.getAttribute("height")) || 450;
		root.setAttribute("viewBox", `0 0 ${vw} ${vh}`);
	}
	return { root, viewW: vw, viewH: vh };
}

function buildSVGFontFamilyStack(preferred = "") {
	const seen = new Set();
	const list = [];
	const push = raw => {
		const name = String(raw || "").replace(/["';<>]/g, "").trim();
		if (!name || seen.has(name.toLowerCase())) return;
		seen.add(name.toLowerCase());
		list.push(/\s/.test(name) ? `"${name}"` : name);
	};
	if (preferred) push(preferred);
	for (const group of DEFAULT_FONT_FAMILIES) {
		for (const alias of group) push(alias);
	}
	list.push("sans-serif");
	return list.join(", ");
}

async function renderSVGToPNG(rawSVG, widthMM = 0, heightMM = 0, preferredFont = "") {
	const { root, viewW, viewH } = sanitizeSVG(rawSVG);
	const fallbackFamily = buildSVGFontFamilyStack(preferredFont);
	if (!String(root.getAttribute("font-family") || "").trim()) {
		root.setAttribute("font-family", fallbackFamily);
	}
	const svgNS = "http://www.w3.org/2000/svg";
	const baseStyle = root.ownerDocument.createElementNS(svgNS, "style");
	baseStyle.textContent = `:where(text,tspan){font-family:${fallbackFamily};}`;
	root.insertBefore(baseStyle, root.firstChild);
	const aspect = viewH / viewW;
	let wMM = Number(widthMM) > 0 ? Number(widthMM) : 0;
	let hMM = Number(heightMM) > 0 ? Number(heightMM) : 0;
	if (!wMM && !hMM) {
		wMM = 140;
		hMM = wMM * aspect;
	} else if (wMM && !hMM) {
		hMM = wMM * aspect;
	} else if (!wMM && hMM) {
		wMM = hMM / aspect;
	}
	const pxPerMM = SVG_RENDER_DPI / 25.4;
	let pxW = Math.max(64, Math.round(wMM * pxPerMM));
	let pxH = Math.max(64, Math.round(hMM * pxPerMM));
	const maxDim = Math.max(pxW, pxH);
	if (maxDim > SVG_MAX_PIXEL_DIM) {
		const scale = SVG_MAX_PIXEL_DIM / maxDim;
		pxW = Math.max(64, Math.round(pxW * scale));
		pxH = Math.max(64, Math.round(pxH * scale));
	}
	root.setAttribute("width", String(pxW));
	root.setAttribute("height", String(pxH));
	const sizedSVG = new XMLSerializer().serializeToString(root);
	const blob = new Blob([sizedSVG], { type: "image/svg+xml;charset=utf-8" });
	const url = URL.createObjectURL(blob);
	try {
		const img = await new Promise((resolve, reject) => {
			const el = new Image();
			el.onload = () => resolve(el);
			el.onerror = () => reject(new Error("SVG渲染失败"));
			el.src = url;
		});
		const pngBlob = await encodeImageBlob(img, pxW, pxH, "image/png");
		return { bytes: new Uint8Array(await pngBlob.arrayBuffer()), widthMM: wMM, heightMM: hMM };
	} finally {
		URL.revokeObjectURL(url);
	}
}

async function optimizeVisionImageBytes(input, maxBytes = VISION_IMAGE_COMPRESS_THRESHOLD, maxSide = VISION_IMAGE_MAX_SIDE, sourceMime = "image/png") {
	const mime = sourceMime === "image/jpg" ? "image/jpeg" : (sourceMime || "image/png");
	const isBlob = input instanceof Blob;
	const srcSize = isBlob ? input.size : (input?.byteLength || 0);
	if (!srcSize) return { blob: isBlob ? input : null, bytes: isBlob ? null : input, mime };
	const srcBlob = isBlob ? input : new Blob([input], { type: mime });
	if (srcSize <= maxBytes && (mime === "image/jpeg" || mime === "image/png")) {
		return { blob: srcBlob, bytes: isBlob ? null : input, mime };
	}
	let bitmap = null;
	let fallbackURL = "";
	let source = null;
	try {
		if (typeof createImageBitmap === "function") {
			try {
				bitmap = await createImageBitmap(srcBlob);
				source = bitmap;
			} catch {}
		}
		if (!source) {
			fallbackURL = URL.createObjectURL(srcBlob);
			source = await new Promise((resolve, reject) => {
				const el = new Image();
				el.onload = () => resolve(el);
				el.onerror = () => reject(new Error("图像解码失败"));
				el.src = fallbackURL;
			});
		}
		const srcW = source.naturalWidth || source.width || 0;
		const srcH = source.naturalHeight || source.height || 0;
		if (!srcW || !srcH) return { blob: srcBlob, bytes: isBlob ? null : input, mime };
		const scale = Math.min(1, maxSide / Math.max(srcW, srcH));
		const dstW = Math.max(1, Math.round(srcW * scale));
		const dstH = Math.max(1, Math.round(srcH * scale));
		const jpegBlob = await encodeImageBlob(source, dstW, dstH, "image/jpeg", 0.85);
		if (jpegBlob?.size > 0 && jpegBlob.size < srcSize) {
			return { blob: jpegBlob, mime: "image/jpeg" };
		}
		return { blob: srcBlob, bytes: isBlob ? null : input, mime };
	} catch {
		return { blob: srcBlob, bytes: isBlob ? null : input, mime };
	} finally {
		bitmap?.close?.();
		if (fallbackURL) URL.revokeObjectURL(fallbackURL);
	}
}

async function readStreamedToolFile(tempDir, res, fallbackName = "") {
	const name = res?.name || res?.files?.[0]?.name || "";
	if (!tempDir || !name) return null;
	const fh = await tempDir.getFileHandle(name);
	const nf = await fh.getFile();
	if (fallbackName) nf.name = fallbackName;
	return nf;
}

function formatMissingGlyphError(err) {
	const mg = err?.missingGlyphs;
	if (!mg || typeof mg !== "object") return err;
	const chars = String(mg.characters || "").trim();
	const codes = Array.isArray(mg.codepoints) && mg.codepoints.length ? mg.codepoints.slice(0, 6).join(",") : "";
	const fontLabel = String(mg.fontName || mg.fontID || "").trim();
	const loc = String(mg.location || "").trim();
	const parts = [];
	if (fontLabel) parts.push(`字体“${fontLabel}”`);
	parts.push(chars ? `缺少字符“${chars}”${codes ? `(${codes})` : ""}` : "缺少部分字形");
	if (loc) parts.push(`（位于${loc}）`);
	const next = new Error(`${parts.join("")}，请改用标准中英文字符或切换其他可用字体`);
	next.missingGlyphs = mg;
	if (err.code) next.code = err.code;
	return next;
}

async function commitWithFontRecovery(ctx, cmd, args, fontArgIdx, checkText = "", targetItem = null) {
	const attempted = new Set();
	const extra = Array.isArray(args[fontArgIdx]) ? [...args[fontArgIdx]] : [];
	while (true) {
		try {
			return await ctx.changeDocument(cmd, ...args);
		} catch (err) {
			const fontID = err?.missingGlyphs?.fontID;
			if (!fontID || attempted.has(fontID)) throw formatMissingGlyphError(err);
			attempted.add(fontID);
			const missingChars = String(err.missingGlyphs?.characters || "");
			const probeText = [...new Set([...String(checkText || ""), ...missingChars])].join("");
			const recovered = await ctx.recoverFont(fontID, probeText, targetItem).catch(() => null);
			if (!recovered?.data) throw formatMissingGlyphError(err);
			const existingIdx = extra.findIndex(item => item?.key === fontID);
			if (existingIdx >= 0) extra[existingIdx] = { key: fontID, data: recovered.data };
			else extra.push({ key: fontID, data: recovered.data });
			args[fontArgIdx] = extra;
		}
	}
}

function extractTableCellText(cell) {
	if (!cell) return "";
	if (typeof cell.text === "string" && cell.text) return cell.text;
	const runs = cell.richText?.runs || cell.content?.runs;
	if (Array.isArray(runs)) return runs.map(r => r?.text || "").join("");
	return "";
}

function buildTableMatrix(tbl) {
	const rows = Number(tbl?.rows) || 0;
	const cols = Number(tbl?.cols) || 0;
	const matrix = Array.from({ length: rows }, () => Array.from({ length: cols }, () => ""));
	const merges = [];
	const cells = Array.isArray(tbl?.cells) ? tbl.cells : [];
	for (const cell of cells) {
		if (!cell || typeof cell !== "object") continue;
		const r = Number(cell.row);
		const c = Number(cell.col);
		if (r >= 0 && r < rows && c >= 0 && c < cols) {
			matrix[r][c] = extractTableCellText(cell);
			const rs = Number(cell.rowSpan) || 1;
			const cs = Number(cell.colSpan) || 1;
			if (rs > 1 || cs > 1) merges.push({ row: r + 1, col: c + 1, rowSpan: rs, colSpan: cs });
		}
	}
	return { rows, cols, matrix, merges };
}

function classifyPageObject(o) {
	if (o?.table || o?.type === "TableObject") return "table";
	if (o?.barcode) return "barcode";
	if (o?.type === "Signature" || (typeof o?.id === "string" && o.id.startsWith("signature:"))) return "signature";
	if (o?.type === "Annotation" || (typeof o?.id === "string" && o.id.startsWith("annotation:"))) return "annotation";
	if (o?.richText) return "richText";
	if (o?.type === "TextObject") return "text";
	if (o?.type === "PathObject") return "path";
	if (o?.type === "ImageObject") return "image";
	return "composite";
}

function normalizeAnnotationKind(rawType, rawSubtype) {
	const t = String(rawType || "").toLowerCase();
	const sub = String(rawSubtype || "").toLowerCase();
	if (t === "link" || (t === "path" && sub === "link")) return "link";
	if (t === "highlight") return "highlight";
	if (t === "watermark") return "watermark";
	if (t === "stamp") return "stamp";
	if (t === "path" || t === "note") return "note";
	return t || "note";
}

function parsePageScopeSet(raw, total) {
	const s = String(raw || "").trim();
	if (!s) return null;
	const set = new Set();
	for (const part of s.split(/[,\s]+/)) {
		const token = part.trim();
		if (!token) continue;
		const seg = token.split("-");
		if (seg.length === 2) {
			const a = Number(seg[0]);
			const b = Number(seg[1]);
			if (Number.isInteger(a) && Number.isInteger(b)) {
				const lo = Math.max(1, Math.min(a, b));
				const hi = Math.min(total, Math.max(a, b));
				for (let p = lo; p <= hi; p++) set.add(p);
			}
		} else {
			const p = Number(token);
			if (Number.isInteger(p) && p >= 1 && p <= total) set.add(p);
		}
	}
	return set;
}

async function fetchAllAnnotations(ctx) {
	const st = ctx.requireDoc();
	if (nativeHost) {
		const items = await ctx.callWASM("ofdgoAnnotationInfos");
		return Array.isArray(items) ? items : [];
	}
	const out = [];
	const total = st.doc.pageCount || 0;
	for (let p = 0; p < total; p += 256) {
		const batch = await ctx.callWASM("ofdgoAnnotationInfos", p, Math.min(256, total - p));
		if (Array.isArray(batch)) out.push(...batch);
	}
	return out;
}

function resolveObjectScope(ids) {
	const list = Array.isArray(ids) ? ids.filter(id => typeof id === "string" && id) : [];
	const hasScoped = list.some(id => id.includes("/"));
	const hasSpecial = list.some(id => id.startsWith("annotation:") || id.startsWith("signature:"));
	if (!hasScoped && !hasSpecial) return { mode: "top", scope: "" };
	if (hasScoped) {
		const parents = list.map(id => id.includes("/") ? id.slice(0, id.lastIndexOf("/")) : "");
		if (parents.every(p => p && p === parents[0])) return { mode: "composite", scope: parents[0] };
	}
	return { mode: "selection", scope: "" };
}

function groupIDsByContainer(ids) {
	const groups = new Map();
	for (const id of Array.isArray(ids) ? ids : []) {
		if (typeof id !== "string" || !id) continue;
		const key = id.includes("/") ? `c:${id.slice(0, id.lastIndexOf("/"))}`
			: id.startsWith("annotation:") ? "special:annotation"
			: id.startsWith("signature:") ? "special:signature"
			: "top";
		if (!groups.has(key)) groups.set(key, []);
		groups.get(key).push(id);
	}
	return [...groups.entries()];
}

async function changePageObjects(ctx, pageIdx, ids, op, ...opArgs) {
	const target = resolveObjectScope(ids);
	if (target.mode === "composite") {
		return await ctx.changeDocument("ofdgoChangeCompositeObjects", pageIdx, target.scope, ids, op, ...opArgs);
	}
	const singleSignatureDirect = target.mode === "selection" && ids.length === 1 && ids[0].startsWith("signature:") && (op === "crop" || op === "resetCrop" || op === "image");
	if (target.mode === "selection" && !singleSignatureDirect) {
		if (op === "order") throw new Error("跨容器混选不支持调整图层顺序，请仅传入同一容器内的对象ID");
		if (op === "group") throw new Error("跨容器混选不支持组合或解组，请仅传入同一容器内的对象ID");
		if (["text", "resetCrop", "crop", "fit", "reshape", "line", "image"].includes(op)) throw new Error("当前操作不支持多容器混选");
		return await ctx.changeDocument("ofdgoChangeSelection", pageIdx, ids, op, ...opArgs);
	}
	switch (op) {
		case "delete":
			return await ctx.changeDocument("ofdgoDeleteObjects", pageIdx, ids);
		case "text":
			return await ctx.changeDocument("ofdgoUpdateText", pageIdx, ids[0], ...opArgs);
		case "paint":
			return await ctx.changeDocument("ofdgoUpdatePathStyle", pageIdx, ids, ...opArgs);
		case "style":
			return await ctx.changeDocument("ofdgoStyleObjects", pageIdx, ids, ...opArgs);
		case "image":
			return await ctx.changeDocument("ofdgoReplaceImage", pageIdx, ids[0], ...opArgs);
		case "resetCrop":
			return await ctx.changeDocument("ofdgoResetImageCrop", pageIdx, ids[0]);
		case "crop":
			return await ctx.changeDocument("ofdgoCropImage", pageIdx, ids[0], ...opArgs);
		case "fit":
			return await ctx.changeDocument("ofdgoFitImage", pageIdx, ids[0], ...opArgs);
		case "reshape":
			return await ctx.changeDocument("ofdgoReshapeObject", pageIdx, ids[0], ...opArgs);
		case "line":
			return await ctx.changeDocument("ofdgoReshapeLine", pageIdx, ids[0], ...opArgs);
		case "resize":
			return await ctx.changeDocument("ofdgoResizeObjects", pageIdx, ids, ...opArgs);
		case "transform":
			return ids.length > 1
				? await ctx.changeDocument("ofdgoTransformObjects", pageIdx, ids, ...opArgs)
				: await ctx.changeDocument("ofdgoTransformObject", pageIdx, ids[0], ...opArgs);
		case "matrix":
			return await ctx.changeDocument("ofdgoTransformMatrix", pageIdx, ids, ...opArgs);
		case "rotate":
			return await ctx.changeDocument("ofdgoRotateObjects", pageIdx, ids, ...opArgs);
		case "flip":
			return await ctx.changeDocument("ofdgoFlipObjects", pageIdx, ids, ...opArgs);
		case "group":
			return await ctx.changeDocument("ofdgoGroupObjects", pageIdx, ids, ...opArgs);
		case "order":
			return await ctx.changeDocument("ofdgoOrderObjects", pageIdx, ids, ...opArgs);
		case "align":
			return ids.length > 1
				? await ctx.changeDocument("ofdgoAlignObjects", pageIdx, ids, ...opArgs)
				: await ctx.changeDocument("ofdgoAlignObject", pageIdx, ids[0], ...opArgs);
		case "distribute":
			return await ctx.changeDocument("ofdgoDistributeObjects", pageIdx, ids, ...opArgs);
		default:
			throw new Error(`不支持的对象操作：${op}`);
	}
}

function roundBox(b) {
	if (!b || typeof b !== "object") return null;
	return { x: roundMM(b.x), y: roundMM(b.y), width: roundMM(b.width), height: roundMM(b.height) };
}

function summarizeObjectCapabilities(caps) {
	if (!caps || typeof caps !== "object") return undefined;
	const out = {};
	for (const key of ["update", "paint", "replaceFont", "reflow", "layoutKnown", "textContent", "rewriteText", "transform", "arrange", "copy", "delete", "order", "replaceImage", "cropImage", "fitImage", "resetCrop", "ungroup", "stretch", "children"]) {
		if (caps[key]) out[key] = true;
	}
	if (caps.reasonCode) out.reasonCode = String(caps.reasonCode);
	if (caps.reason) out.reason = String(caps.reason);
	return Object.keys(out).length ? out : undefined;
}

function formatGradientDetail(raw) {
	if (!raw || typeof raw !== "object") return undefined;
	let parsed = null;
	try { parsed = typeof raw.paint === "string" ? JSON.parse(raw.paint) : null; } catch {}
	const type = parsed?.RadialShd ? "radial" : "linear";
	const out = { type };
	if (type === "linear" && parsed?.AxialShd?.StartPoint && parsed?.AxialShd?.EndPoint) {
		const s = String(parsed.AxialShd.StartPoint).trim().split(/\s+/).map(Number);
		const e = String(parsed.AxialShd.EndPoint).trim().split(/\s+/).map(Number);
		if (s.length >= 2 && e.length >= 2 && s.every(Number.isFinite) && e.every(Number.isFinite)) {
			out.angle = Math.round(Math.atan2(e[1] - s[1], e[0] - s[0]) * 180 / Math.PI * 100) / 100;
		}
	}
	if (Array.isArray(raw.stops) && raw.stops.length) {
		out.stops = raw.stops.map(s => {
			const entry = { offset: Math.round((Number(s.position) || 0) * 100) / 10000, color: String(s.color || "") };
			const trans = Number(s.transparency) || 0;
			if (trans > 0) entry.opacity = Math.round((1 - trans / 100) * 1000) / 1000;
			return entry;
		});
	}
	return out;
}

function formatPatternDetail(raw) {
	if (!raw || typeof raw !== "object") return undefined;
	const out = {};
	if (Number.isFinite(Number(raw.width))) out.width = roundMM(raw.width);
	if (Number.isFinite(Number(raw.height))) out.height = roundMM(raw.height);
	if (Number.isFinite(Number(raw.xStep))) out.xStep = roundMM(raw.xStep);
	if (Number.isFinite(Number(raw.yStep))) out.yStep = roundMM(raw.yStep);
	if (raw.ctm) out.ctm = String(raw.ctm);
	return Object.keys(out).length ? out : undefined;
}

function formatDestDetail(dest, pages) {
	if (!dest || typeof dest !== "object") return undefined;
	const out = {};
	if (dest.Type) out.type = String(dest.Type);
	if (dest.PageID) {
		out.pageID = String(dest.PageID);
		const idx = Array.isArray(pages) ? pages.findIndex(p => String(p?.id || "") === out.pageID) : -1;
		if (idx >= 0) out.page = idx + 1;
	}
	if (dest.Left !== undefined && dest.Left !== null) out.left = roundMM(dest.Left);
	if (dest.Top !== undefined && dest.Top !== null) out.top = roundMM(dest.Top);
	if (dest.Right !== undefined && dest.Right !== null) out.right = roundMM(dest.Right);
	if (dest.Bottom !== undefined && dest.Bottom !== null) out.bottom = roundMM(dest.Bottom);
	if (dest.Zoom !== undefined && dest.Zoom !== null) out.zoom = roundMM(dest.Zoom);
	return out;
}

function formatObjectActionDetail(action, pages) {
	if (!action || typeof action !== "object") return null;
	const out = { event: String(action.Event || "CLICK") };
	if (action.URI?.URI) {
		out.uri = String(action.URI.URI);
		if (action.URI.Base) out.base = String(action.URI.Base);
		if (action.URI.Target) out.target = String(action.URI.Target);
	}
	if (action.Goto?.Dest) {
		const dest = formatDestDetail(action.Goto.Dest, pages);
		if (dest) Object.assign(out, dest);
	}
	if (action.Goto?.Bookmark?.Name) out.bookmark = String(action.Goto.Bookmark.Name);
	if (action.GotoA?.AttachID) {
		out.attachID = String(action.GotoA.AttachID);
		if (typeof action.GotoA.NewWindow === "boolean") out.newWindow = action.GotoA.NewWindow;
	}
	return out;
}

function formatObjectLinkDetail(raw, pages) {
	if (!raw) return undefined;
	let parsed = null;
	try { parsed = typeof raw === "string" ? JSON.parse(raw) : raw; } catch { return String(raw); }
	if (!parsed || typeof parsed !== "object") return undefined;
	if (parsed.URI?.URI) {
		const out = { uri: String(parsed.URI.URI) };
		if (parsed.URI.Base) out.base = String(parsed.URI.Base);
		if (parsed.URI.Target) out.target = String(parsed.URI.Target);
		return out;
	}
	const dest = parsed.Goto?.Dest || parsed.Dest;
	if (dest) return formatDestDetail(dest, pages);
	return parsed;
}

function formatObjectBorderDetail(o) {
	if (!o?.imageBorder && (!o?.borderStyle || o.borderStyle === "null")) return undefined;
	let parsed = null;
	try { parsed = typeof o.borderStyle === "string" ? JSON.parse(o.borderStyle) : o.borderStyle; } catch {}
	if (!parsed || typeof parsed !== "object") return o.imageBorder ? { enabled: true, color: o.borderColor || "#000000" } : undefined;
	const out = { enabled: true };
	if (parsed.LineWidth !== undefined) out.lineWidth = roundMM(parsed.LineWidth);
	const hr = parsed.HorizonalCornerRadius ?? parsed.HorizontalRadius;
	const vr = parsed.VerticalCornerRadius ?? parsed.VerticalRadius;
	if (Number(hr)) out.horizontalRadius = roundMM(hr);
	if (Number(vr)) out.verticalRadius = roundMM(vr);
	if (o.borderColor) out.color = String(o.borderColor);
	return out;
}

function buildDestPayload(raw, pages) {
	if (!raw || typeof raw !== "object") return null;
	let pageID = String(raw.pageID || raw.PageID || "").trim();
	const pNum = Math.trunc(Number(raw.page) || 0);
	if (!pageID && pNum > 0 && Array.isArray(pages)) {
		const clamped = clampPage(pNum, pages.length, 1);
		pageID = String(pages[clamped - 1]?.id || "");
	}
	if (!pageID) throw new Error("内部跳转链接缺少有效目标页码");
	const hasCoords = raw.left !== undefined || raw.Left !== undefined || raw.top !== undefined || raw.Top !== undefined || raw.zoom !== undefined || raw.Zoom !== undefined;
	const dest = { Type: String(raw.type || raw.Type || (hasCoords ? "XYZ" : "Fit")), PageID: pageID };
	const setNum = (srcKey, altKey, dstKey) => {
		const v = raw[srcKey] !== undefined ? raw[srcKey] : raw[altKey];
		if (v !== undefined && v !== null && Number.isFinite(Number(v))) dest[dstKey] = Number(v);
	};
	setNum("left", "Left", "Left");
	setNum("top", "Top", "Top");
	setNum("right", "Right", "Right");
	setNum("bottom", "Bottom", "Bottom");
	setNum("zoom", "Zoom", "Zoom");
	return dest;
}

function normalizeBorderStyleInput(raw) {
	if (raw === null || raw === false) return JSON.stringify({ Enabled: false });
	if (typeof raw !== "object") throw new Error("borderStyle参数无效");
	if (raw.enabled === false || raw.Enabled === false) return JSON.stringify({ Enabled: false });
	const border = { Enabled: true };
	const lw = raw.lineWidth ?? raw.LineWidth;
	if (lw !== undefined && Number.isFinite(Number(lw))) border.LineWidth = Math.max(0, Number(lw));
	const hr = raw.horizontalRadius ?? raw.HorizontalRadius ?? raw.HorizonalCornerRadius;
	if (hr !== undefined && Number.isFinite(Number(hr))) border.HorizontalRadius = Math.max(0, Number(hr));
	const vr = raw.verticalRadius ?? raw.VerticalRadius ?? raw.VerticalCornerRadius;
	if (vr !== undefined && Number.isFinite(Number(vr))) border.VerticalRadius = Math.max(0, Number(vr));
	const color = raw.color ?? raw.Color;
	if (typeof color === "string" && color.trim()) border.Color = { Value: color.trim() };
	else if (color && typeof color === "object" && color.Value) border.Color = color;
	return JSON.stringify(border);
}

function normalizeObjectLinkInput(raw, pages) {
	if (raw === null || raw === false) return "null";
	if (typeof raw === "string") {
		const uri = raw.trim();
		return uri ? JSON.stringify({ URI: { URI: uri } }) : "null";
	}
	if (typeof raw !== "object") throw new Error("link参数无效");
	if (raw.clear === true || raw.enabled === false) return "null";
	const uriRaw = raw.uri ?? raw.URI;
	if (typeof uriRaw === "string" && uriRaw.trim()) {
		const uriObj = { URI: uriRaw.trim() };
		if (raw.base || raw.Base) uriObj.Base = String(raw.base || raw.Base).trim();
		if (raw.target || raw.Target) uriObj.Target = String(raw.target || raw.Target).trim();
		return JSON.stringify({ URI: uriObj });
	}
	if (uriRaw && typeof uriRaw === "object" && String(uriRaw.URI || uriRaw.uri || "").trim()) {
		return JSON.stringify({ URI: { ...uriRaw, URI: String(uriRaw.URI || uriRaw.uri).trim() } });
	}
	const hasDestField = raw.page !== undefined || raw.pageID !== undefined || raw.PageID !== undefined;
	const destRaw = raw.dest || raw.Dest || raw.Goto?.Dest || (hasDestField ? raw : null);
	if (destRaw) return JSON.stringify({ Dest: buildDestPayload(destRaw, pages) });
	return "null";
}

function normalizeObjectActionsInput(rawList, pages) {
	if (!Array.isArray(rawList)) throw new Error("actions必须为数组");
	const out = [];
	for (const entry of rawList) {
		if (!entry || typeof entry !== "object") continue;
		const act = { Event: String(entry.event || entry.Event || "CLICK").toUpperCase() };
		const uriRaw = entry.uri ?? entry.URI;
		if (typeof uriRaw === "string" && uriRaw.trim()) {
			act.URI = { URI: uriRaw.trim() };
			if (entry.base || entry.Base) act.URI.Base = String(entry.base || entry.Base).trim();
			if (entry.target || entry.Target) act.URI.Target = String(entry.target || entry.Target).trim();
		} else if (uriRaw && typeof uriRaw === "object" && String(uriRaw.URI || uriRaw.uri || "").trim()) {
			act.URI = { ...uriRaw, URI: String(uriRaw.URI || uriRaw.uri).trim() };
		} else if (entry.Goto && typeof entry.Goto === "object") {
			const gotoObj = { ...entry.Goto };
			if (gotoObj.Dest) gotoObj.Dest = buildDestPayload(gotoObj.Dest, pages);
			act.Goto = gotoObj;
		} else if (entry.dest || entry.Dest || entry.page || entry.pageID || entry.PageID) {
			act.Goto = { Dest: buildDestPayload(entry.dest || entry.Dest || entry, pages) };
		} else if (entry.bookmark) {
			act.Goto = { Bookmark: { Name: String(entry.bookmark) } };
		} else if (entry.attachID || entry.GotoA?.AttachID) {
			act.GotoA = { AttachID: String(entry.attachID || entry.GotoA.AttachID) };
			if (typeof entry.newWindow === "boolean") act.GotoA.NewWindow = entry.newWindow;
			else if (typeof entry.GotoA?.NewWindow === "boolean") act.GotoA.NewWindow = entry.GotoA.NewWindow;
		} else {
			throw new Error("动作缺少有效目标（uri、page、bookmark或attachID）");
		}
		out.push(act);
	}
	return out;
}

function formatBarcodeInfo(bc) {
	if (!bc || typeof bc !== "object") return undefined;
	const kind = String(bc.kind || "").trim().toLowerCase();
	const out = { kind, content: String(bc.content ?? "") };
	if (bc.errorLevel) out.errorLevel = String(bc.errorLevel);
	if (kind === "code128" || kind === "ean13") out.showText = Boolean(bc.showText);
	else if (typeof bc.showText === "boolean" && bc.showText) out.showText = true;
	if (bc.foreground) out.foreground = String(bc.foreground);
	if (bc.background) out.background = String(bc.background);
	return out;
}

function buildBarcodeOptions(raw, prev = null) {
	const prevKind = prev?.kind ? String(prev.kind).trim().toLowerCase() : "";
	const kind = raw.kind !== undefined ? String(raw.kind || "").trim().toLowerCase() : (prevKind || "qr");
	if (!BARCODE_KINDS.has(kind)) throw new Error("条码类型须为qr、code128、ean13或pdf417");
	const content = raw.content !== undefined ? String(raw.content) : String(prev?.content ?? "");
	if (!content.trim()) throw new Error("条码内容不能为空");
	const sameKind = Boolean(prevKind && prevKind === kind);
	const def = BARCODE_DEFAULTS[kind];
	const fgRaw = raw.foreground !== undefined ? String(raw.foreground).trim() : String(prev?.foreground || "").trim();
	const bgRaw = raw.background !== undefined ? String(raw.background).trim() : String(prev?.background || "").trim();
	const opts = {
		kind,
		content,
		foreground: fgRaw || "#000000",
		background: bgRaw || "#ffffff",
	};
	if (kind === "qr" || kind === "pdf417") {
		const errRaw = raw.errorLevel !== undefined ? String(raw.errorLevel).trim() : (sameKind ? String(prev?.errorLevel || "").trim() : "");
		opts.errorLevel = errRaw || def.errorLevel;
	}
	if (kind === "code128" || kind === "ean13") {
		opts.showText = typeof raw.showText === "boolean" ? raw.showText : (sameKind ? Boolean(prev?.showText) : def.showText);
	}
	return opts;
}

function describePageObject(o) {
	const kind = classifyPageObject(o);
	const out = {
		id: o.id,
		kind,
		x: roundMM(o.x),
		y: roundMM(o.y),
		width: roundMM(o.width),
		height: roundMM(o.height),
	};
	if (o.template || (typeof o.id === "string" && o.id.startsWith("template:"))) {
		out.inTemplate = true;
		if (o.template) out.templateID = String(o.template);
	}
	if (o.parent) out.parent = String(o.parent);
	if ((kind === "composite" || kind === "annotation") && o.capabilities?.children) out.hasChildren = true;
	if (kind === "richText") {
		const rt = o.richText;
		const firstFmt = rt?.runs?.[0]?.format || {};
		const text = (rt?.runs || []).map(r => r?.text || "").join("") || o.text || "";
		out.fontSize = firstFmt.size ? mmToPt(firstFmt.size) : (o.size ? mmToPt(o.size) : 0);
		if (firstFmt.color) out.color = firstFmt.color;
		if (firstFmt.bold) out.bold = true;
		if (firstFmt.italic) out.italic = true;
		if (firstFmt.underline) out.underline = true;
		if (rt?.layout?.align) out.align = rt.layout.align;
		if (rt?.layout?.lineHeight) out.lineHeight = mmToPt(rt.layout.lineHeight);
		out.text = text.length > 240 ? `${text.slice(0, 240)}...` : text;
	} else if (kind === "text") {
		if (o.size) out.fontSize = mmToPt(o.size);
		if (o.color) out.color = o.color;
		out.text = String(o.text || "").slice(0, 240);
	} else if (kind === "path") {
		if (o.shape) out.shape = o.shape;
		if (o.fill !== undefined) out.fill = Boolean(o.fill);
		if (o.fillColor) out.fillColor = o.fillColor;
		if (o.stroke !== undefined) out.stroke = Boolean(o.stroke);
		if (o.strokeColor) out.strokeColor = o.strokeColor;
		if (o.lineWidth) out.lineWidth = roundMM(o.lineWidth);
	} else if (kind === "table") {
		const { rows, cols, matrix } = buildTableMatrix(o.table);
		out.rows = rows;
		out.cols = cols;
		if (Array.isArray(o.table?.cells) && o.table.cells.length && matrix.length) {
			out.preview = matrix.slice(0, 6).map(r => r.map(t => t.slice(0, 40)));
		}
	} else if (kind === "image") {
		if (o.imageResource) out.resourceID = String(o.imageResource);
		if (Number(o.imageWidth) > 0 && Number(o.imageHeight) > 0) {
			out.pixelWidth = Math.trunc(Number(o.imageWidth));
			out.pixelHeight = Math.trunc(Number(o.imageHeight));
		}
		if (o.cropped) out.cropped = true;
	} else if (kind === "barcode") {
		const bc = formatBarcodeInfo(o.barcode);
		if (bc) out.barcode = bc;
	} else if (kind === "signature") {
		if (o.sealName) out.sealName = String(o.sealName);
		if (o.sealType) out.sealType = String(o.sealType);
		if (o.cropped) out.cropped = true;
	} else if (kind === "annotation") {
		if (o.annotationType) out.annotationType = String(o.annotationType);
		if (o.remark) out.remark = String(o.remark).slice(0, 120);
	} else if (o.text) {
		out.text = String(o.text).slice(0, 240);
	}
	if (o.readOnly) out.readOnly = true;
	return out;
}

function extractReadOnlyTableMatrix(target, pageTextRaw) {
	const rows = Math.max(0, Number(target?.table?.rows) || 0);
	const cols = Math.max(0, Number(target?.table?.cols) || 0);
	const matrix = Array.from({ length: rows }, () => Array.from({ length: cols }, () => ""));
	if (!rows || !cols || !pageTextRaw) return { rows, cols, matrix, merges: [] };
	let parsed = pageTextRaw;
	if (typeof parsed?.text === "string") {
		try { parsed = parsed.text ? JSON.parse(parsed.text) : null; } catch { parsed = null; }
	} else if (parsed?.text && typeof parsed.text === "object") {
		parsed = parsed.text;
	}
	const runs = Array.isArray(parsed?.runs) ? parsed.runs : [];
	if (!runs.length) return { rows, cols, matrix, merges: [] };
	const tx = Number(target.x) || 0;
	const ty = Number(target.y) || 0;
	const tw = Math.max(1e-3, Number(target.width) || 0);
	const th = Math.max(1e-3, Number(target.height) || 0);
	const pad = 1.0;
	const cellParts = Array.from({ length: rows }, () => Array.from({ length: cols }, () => []));
	for (let rIdx = 0; rIdx < runs.length; rIdx++) {
		const run = runs[rIdx];
		const str = String(run?.text || "");
		const spans = Array.isArray(run?.spans) ? run.spans : [];
		if (!str || !spans.length) continue;
		const chars = [...str];
		for (let sIdx = 0; sIdx < spans.length; sIdx++) {
			const sp = spans[sIdx];
			const m = sp?.matrix;
			if (!Array.isArray(m) || m.length < 6) continue;
			const sx = Number(m[4]);
			const sy = Number(m[5]);
			const sw = Math.hypot(Number(m[0]) || 0, Number(m[1]) || 0);
			const sh = Math.hypot(Number(m[2]) || 0, Number(m[3]) || 0);
			const cx = sx + sw * 0.5;
			const cy = sy + sh * 0.5;
			if (cx < tx - pad || cx > tx + tw + pad || cy < ty - pad || cy > ty + th + pad) continue;
			const start = Math.max(0, Number(sp.start) || 0);
			const end = Math.min(chars.length, Number(sp.end) || start);
			const piece = chars.slice(start, end).join("");
			if (!piece) continue;
			const row = Math.max(0, Math.min(rows - 1, Math.floor((cy - ty) / th * rows)));
			const col = Math.max(0, Math.min(cols - 1, Math.floor((cx - tx) / tw * cols)));
			cellParts[row][col].push({ x: sx, y: sy, text: piece });
		}
	}
	for (let r = 0; r < rows; r++) {
		for (let c = 0; c < cols; c++) {
			const list = cellParts[r][c];
			if (!list.length) continue;
			list.sort((a, b) => (Math.abs(a.y - b.y) > 1.5 ? a.y - b.y : a.x - b.x));
			matrix[r][c] = list.map(it => it.text).join("").trim();
		}
	}
	return { rows, cols, matrix, merges: [] };
}

async function describeCreatedObject(ctx, pageIdx, fallback = {}, createdID = "") {
	const id = createdID || ctx.getState().lastChangedIDs?.[0] || "";
	const res = { ok: true, page: pageIdx + 1, ...fallback };
	if (!id) return res;
	res.objectID = id;
	try {
		const det = await ctx.callWASM("ofdgoObjectDetail", pageIdx, [id]);
		const obj = Array.isArray(det?.objects) ? det.objects.find(o => o?.id === id) || det.objects[0] : null;
		if (obj) {
			res.x = roundMM(obj.x);
			res.y = roundMM(obj.y);
			res.width = roundMM(obj.width);
			res.height = roundMM(obj.height);
			if (obj.imageResource) res.resourceID = String(obj.imageResource);
			if (Number(obj.imageWidth) > 0 && Number(obj.imageHeight) > 0) {
				res.pixelWidth = Math.trunc(Number(obj.imageWidth));
				res.pixelHeight = Math.trunc(Number(obj.imageHeight));
			}
			const bc = formatBarcodeInfo(obj.barcode);
			if (bc) res.barcode = bc;
		}
	} catch {}
	return res;
}

function normalizeHeaderFooterSlots(raw, prefix) {
	const nested = raw?.[prefix];
	const pick = (flatKey, subKey) => String(raw?.[flatKey] || nested?.[subKey] || "");
	const cap = prefix[0].toUpperCase() + prefix.slice(1);
	return {
		left: pick(`${prefix}Left`, "left") || String(raw?.[`${prefix}NormalLeft`] || nested?.normal?.left || ""),
		center: pick(`${prefix}Center`, "center") || String(raw?.[`${prefix}NormalCenter`] || nested?.normal?.center || ""),
		right: pick(`${prefix}Right`, "right") || String(raw?.[`${prefix}NormalRight`] || nested?.normal?.right || ""),
		first: {
			left: String(raw?.[`first${cap}Left`] || nested?.first?.left || ""),
			center: String(raw?.[`first${cap}Center`] || nested?.first?.center || ""),
			right: String(raw?.[`first${cap}Right`] || nested?.first?.right || ""),
		},
		even: {
			left: String(raw?.[`even${cap}Left`] || nested?.even?.left || ""),
			center: String(raw?.[`even${cap}Center`] || nested?.even?.center || ""),
			right: String(raw?.[`even${cap}Right`] || nested?.even?.right || ""),
		},
	};
}

function hasAnySlotText(slots) {
	return Boolean(
		slots.left || slots.center || slots.right
		|| slots.first.left || slots.first.center || slots.first.right
		|| slots.even.left || slots.even.center || slots.even.right
	);
}

function buildHeaderFooterRuleSpec(hf, headerFont, footerFont) {
	const hfSize = ptToMM(hf.fontSize);
	const hfColor = hf.color ? String(hf.color) : "";
	const hSlots = normalizeHeaderFooterSlots(hf, "header");
	const fSlots = normalizeHeaderFooterSlots(hf, "footer");
	const hLine = hf.headerLine || hf.header?.line?.style || "";
	const fLine = hf.footerLine || hf.footer?.line?.style || "";
	const hasContent = hasAnySlotText(hSlots) || hasAnySlotText(fSlots) || (hLine && hLine !== "none") || (fLine && fLine !== "none");
	if (!hasContent) return null;
	const hasEven = Boolean(
		hSlots.even.left || hSlots.even.center || hSlots.even.right
		|| fSlots.even.left || fSlots.even.center || fSlots.even.right
	);
	const hasFirst = Boolean(
		hSlots.first.left || hSlots.first.center || hSlots.first.right
		|| fSlots.first.left || fSlots.first.center || fSlots.first.right
	);
	const buildBand = (font, slots, line) => {
		const band = {
			font,
			size: hfSize || undefined,
			color: hfColor || undefined,
			normal: { left: slots.left, center: slots.center, right: slots.right },
			line: line && line !== "none" ? { style: line } : undefined,
		};
		if (slots.first.left || slots.first.center || slots.first.right) band.first = slots.first;
		if (slots.even.left || slots.even.center || slots.even.right) band.even = slots.even;
		return band;
	};
	return {
		pages: hf.pages ? String(hf.pages) : "",
		differentFirst: Boolean(hf.differentFirst || hasFirst),
		differentOddEven: Boolean(hf.differentOddEven || hasEven),
		overlap: hf.overlap || "overlay",
		pageStart: Number(hf.pageStart) > 0 ? Math.trunc(Number(hf.pageStart)) : 1,
		pageStyle: hf.pageStyle ? String(hf.pageStyle) : "",
		header: buildBand(headerFont, hSlots, hLine),
		footer: buildBand(footerFont, fSlots, fLine),
		bates: hf.batesPrefix || hf.batesStart || hf.batesDigits
			? { prefix: hf.batesPrefix || "", start: Number(hf.batesStart) || 1, digits: Number(hf.batesDigits) || 6 }
			: undefined,
	};
}

function normalizeOutlineTreeInput(items) {
	if (!Array.isArray(items)) return [];
	const out = [];
	for (const it of items) {
		if (!it || typeof it !== "object") continue;
		const title = normalizeModelText(String(it.title || "")).trim();
		if (!title) continue;
		const node = {
			title,
			expanded: it.expanded !== false,
		};
		const p = Math.trunc(Number(it.page) || 0);
		if (p > 0) node.page = p;
		if (Array.isArray(it.children) && it.children.length) {
			const children = normalizeOutlineTreeInput(it.children);
			if (children.length) node.children = children;
		}
		out.push(node);
	}
	return out;
}

function makeRichTextFontBinder(ctx, usedNames = null) {
	const extraFonts = [];
	const resolvedMap = new Map();
	const register = (cacheKey, f, allowEmptyKey = false) => {
		if (!allowEmptyKey && !cacheKey) return "";
		let ref = "";
		if (f.fontID) {
			ref = f.fontID;
		} else if (f.bytes) {
			const same = extraFonts.find(it => it.choiceKey && f.choiceKey && it.choiceKey === f.choiceKey);
			if (same) {
				ref = same.key;
			} else {
				ref = `__ai_font_${extraFonts.length + 1}`;
				extraFonts.push({ key: ref, data: f.bytes, choiceKey: f.choiceKey || "", name: f.name || "" });
			}
		}
		if (usedNames && f.name) usedNames.add(f.name);
		if (cacheKey) resolvedMap.set(cacheKey, ref);
		return ref;
	};
	const bind = async name => {
		const raw = String(name || "").trim();
		const cacheKey = normFontKey(raw);
		if (resolvedMap.has(cacheKey)) return resolvedMap.get(cacheKey);
		const f = await ctx.resolveFont(raw);
		const ref = register(cacheKey, f, true);
		resolvedMap.set(cacheKey, ref);
		return ref;
	};
	const seed = (rawName, f) => {
		const ref = register(normFontKey(rawName), f, true);
		if (f.name) resolvedMap.set(normFontKey(f.name), ref);
		return ref;
	};
	return {
		bind,
		seed,
		entries: () => extraFonts.map(({ key, choiceKey, name }) => ({ key, choiceKey, name })),
		payload: () => extraFonts.length ? extraFonts.map(({ key, data }) => ({ key, data })) : null,
	};
}

async function buildRichRuns(rawRuns, baseFmt, binder) {
	const out = [];
	for (const r of rawRuns) {
		if (!r || typeof r !== "object") continue;
		const txt = normalizeModelText(String(r.text ?? ""));
		if (!txt) continue;
		out.push({
			text: txt,
			format: {
				...baseFmt,
				font: r.font ? await binder.bind(r.font) : baseFmt.font,
				size: r.fontSize ? ptToMM(r.fontSize) : baseFmt.size,
				color: r.color ? String(r.color) : baseFmt.color,
				background: r.background ? String(r.background) : (baseFmt.background || ""),
				bold: typeof r.bold === "boolean" ? r.bold : baseFmt.bold,
				italic: typeof r.italic === "boolean" ? r.italic : baseFmt.italic,
				underline: typeof r.underline === "boolean" ? r.underline : baseFmt.underline,
				strikeout: typeof r.strikeout === "boolean" ? r.strikeout : baseFmt.strikeout,
			},
		});
	}
	return out;
}

function resolveMoveInsertSlot(range, targetPage, pageCount) {
	const selected = new Set();
	for (const rawPart of String(range || "").split(/[,\s]+/)) {
		const part = rawPart.trim();
		if (!part) continue;
		const seg = part.split("-");
		if (seg.length === 2) {
			const a = Number(seg[0]);
			const b = Number(seg[1]);
			if (Number.isInteger(a) && Number.isInteger(b)) {
				const lo = Math.max(1, Math.min(a, b));
				const hi = Math.min(pageCount, Math.max(a, b));
				for (let p = lo; p <= hi; p++) selected.add(p - 1);
			}
		} else {
			const p = Number(part);
			if (Number.isInteger(p) && p >= 1 && p <= pageCount) selected.add(p - 1);
		}
	}
	const dst = Math.max(0, Math.min(Math.max(0, pageCount - selected.size), (Number(targetPage) || 1) - 1));
	if (dst === 0) return 0;
	let unselected = 0;
	for (let i = 0; i < pageCount; i++) {
		if (selected.has(i)) continue;
		unselected++;
		if (unselected === dst) return i + 1;
	}
	return pageCount;
}

function normalizeGradientInput(raw) {
	if (!raw || typeof raw !== "object") return null;
	const rawStops = Array.isArray(raw.stops) ? raw.stops : [];
	const stops = [];
	for (const s of rawStops) {
		if (!s || typeof s !== "object") continue;
		const color = String(s.color || "").trim();
		const offset = Number(s.offset);
		if (!color || !Number.isFinite(offset)) continue;
		stops.push({ offset: Math.max(0, Math.min(1, offset)), color });
	}
	if (stops.length < 2) return null;
	const type = String(raw.type || "linear").toLowerCase() === "radial" ? "radial" : "linear";
	const angle = Number.isFinite(Number(raw.angle)) ? Number(raw.angle) : 0;
	return { type, angle, stops };
}

function parseHexAlpha(raw) {
	const s = String(raw || "").trim();
	if (/^#[0-9a-f]{8}$/i.test(s)) return parseInt(s.slice(7, 9), 16);
	if (/^#[0-9a-f]{4}$/i.test(s)) return parseInt(s[4] + s[4], 16);
	return null;
}

async function normalizeFlowRunsInput(rawRuns, bindFont) {
	const out = [];
	for (const r of Array.isArray(rawRuns) ? rawRuns : []) {
		if (typeof r === "string") {
			out.push({ text: normalizeModelText(r) });
			continue;
		}
		if (!r || typeof r !== "object") continue;
		const item = { text: normalizeModelText(String(r.text ?? "")) };
		if (r.font) item.font = await bindFont(r.font);
		if (r.fontSize) item.fontSize = ptToMM(r.fontSize);
		if (r.color) item.color = String(r.color);
		if (r.background) item.background = String(r.background);
		if (typeof r.bold === "boolean") item.bold = r.bold;
		if (typeof r.italic === "boolean") item.italic = r.italic;
		if (typeof r.underline === "boolean") item.underline = r.underline;
		if (typeof r.strikeout === "boolean") item.strikeout = r.strikeout;
		if (r.link && typeof r.link === "object") {
			const link = {};
			if (r.link.uri) link.uri = String(r.link.uri).trim();
			if (Number(r.link.page) > 0) link.page = Math.trunc(Number(r.link.page));
			if (Number(r.link.top) > 0) link.top = Number(r.link.top);
			if (link.uri || link.page) item.link = link;
		}
		out.push(item);
	}
	return out;
}

function missingFontError() {
	return new Error(nativeHost ? "未找到可用字体，请确认系统或文档中存在可用字体" : "请先在右侧“文档”面板点击“系统”或“添加”载入字体");
}

async function normalizeFlowListNodes(rawNodes, bindFont, depth = 0) {
	if (!Array.isArray(rawNodes) || depth > 8) return [];
	const out = [];
	for (const raw of rawNodes) {
		if (typeof raw === "string") {
			out.push({ text: normalizeModelText(raw) });
			continue;
		}
		if (!raw || typeof raw !== "object") continue;
		const node = {};
		if (raw.text !== undefined) node.text = normalizeModelText(String(raw.text ?? ""));
		if (Array.isArray(raw.runs) && raw.runs.length) node.runs = await normalizeFlowRunsInput(raw.runs, bindFont);
		if (raw.listStyle) node.listStyle = String(raw.listStyle);
		else if (typeof raw.ordered === "boolean") node.listStyle = raw.ordered ? "decimal" : "bullet";
		if (Number(raw.listStart) > 0) node.listStart = Math.trunc(Number(raw.listStart));
		if (Array.isArray(raw.children) && raw.children.length) {
			const children = await normalizeFlowListNodes(raw.children, bindFont, depth + 1);
			if (children.length) node.children = children;
		}
		if (node.text !== undefined || node.runs?.length || node.children?.length) out.push(node);
	}
	return out;
}

async function readExportedBinaryBytes(result) {
	if (!result) return null;
	const data = result.data || result;
	if (data?.bytes instanceof Uint8Array) return data.bytes;
	if (ArrayBuffer.isView(data?.bytes)) return new Uint8Array(data.bytes.buffer, data.bytes.byteOffset, data.bytes.byteLength);
	if (data?.blob instanceof Uint8Array) return data.blob;
	if (ArrayBuffer.isView(data?.blob)) return new Uint8Array(data.blob.buffer, data.blob.byteOffset, data.blob.byteLength);
	if (data?.blob instanceof Blob) return new Uint8Array(await data.blob.arrayBuffer());
	return null;
}

async function extractCrossTabImageBytes(ctx, sourceTabId, { page = 1, objectID = "", resourceID = "" } = {}) {
	const cleanObj = String(objectID || "").trim();
	const cleanRes = String(resourceID || "").trim();
	if (!cleanObj && !cleanRes) throw new Error("请提供来源resourceID图片资源ID或objectID对象ID");
	const isDirectImageFormat = bytes => {
		if (!bytes || bytes.length < 4) return false;
		if (bytes[0] === 0x89 && bytes[1] === 0x50 && bytes[2] === 0x4e && bytes[3] === 0x47) return true;
		if (bytes[0] === 0xff && bytes[1] === 0xd8 && bytes[2] === 0xff) return true;
		if (bytes[0] === 0x42 && bytes[1] === 0x4d) return true;
		return false;
	};
	return ctx.withSourceTab(sourceTabId, async sourceCtx => {
		const srcSt = sourceCtx.requireDoc();
		const srcPageIdx = clampPage(page, srcSt.doc.pageCount, 1) - 1;
		if (cleanRes && !cleanObj) {
			const exported = await sourceCtx.callWASM("ofdgoExportResource", JSON.stringify(["Image", cleanRes]), null).catch(() => null);
			const rawBytes = await readExportedBinaryBytes(exported);
			if (isDirectImageFormat(rawBytes)) return { bytes: rawBytes, sourceName: sourceCtx.tabName, resourceID: cleanRes };
		}
		const inspected = await sourceCtx.callWASM("ofdgoInspectImage", srcPageIdx, cleanObj, cleanRes, 0, { format: "png" });
		const rawBytes = await readExportedBinaryBytes(inspected);
		if (!rawBytes?.length) throw new Error("未能从来源标签读取指定图片");
		const data = inspected?.data || inspected;
		return {
			bytes: rawBytes,
			sourceName: sourceCtx.tabName,
			resourceID: data?.resourceID || cleanRes,
			pixelWidth: Number(data?.outputWidth || data?.pixelWidth) || 0,
			pixelHeight: Number(data?.outputHeight || data?.pixelHeight) || 0,
		};
	});
}

const AI_TOOLS = [
	{
		name: "get_document_info",
		label: () => "读取文档",
		description: "获取文档概况：文件名、标题、作者、页数、每页尺寸(mm)区间、当前页、编辑态、选中对象、眉脚状态以及内嵌图片与附件资源清单。",
		parameters: { type: "object", properties: {} },
		async run(ctx) {
			const st = ctx.getState();
			if (!st.doc) return { detail: "未打开", result: { opened: false, availableFonts: await ctx.listAvailableFonts(40, true) } };
			const rawResources = await ctx.callWASM("ofdgoDeclaredResources").catch(() => []);
			const images = (Array.isArray(rawResources) ? rawResources : [])
				.filter(r => r && r.kind === "Image" && !r.missing && r.id)
				.slice(0, 40)
				.map(r => ({ id: String(r.id), ...(r.name ? { name: r.name } : {}), ...(r.format ? { format: r.format } : {}), ...(Number(r.size) > 0 ? { size: Number(r.size) } : {}) }));
			const attachments = (Array.isArray(st.doc.attachments) ? st.doc.attachments : [])
				.filter(a => a && a.id)
				.slice(0, 40)
				.map(a => ({ id: String(a.id), name: a.name || String(a.id), ...(a.format ? { format: a.format } : {}), ...(Number(a.size) > 0 ? { size: Number(a.size) } : {}) }));
			return {
				detail: `共${st.doc.pageCount}页`,
				result: {
					opened: true,
					name: st.fileName || "",
					format: st.doc.format || "",
					title: st.doc.title || "",
					author: st.doc.author || "",
					subject: st.doc.subject || "",
					editing: Boolean(st.editing),
					currentPage: st.pageIndex + 1,
					pageCount: st.doc.pageCount,
					pages: summarizePageSizes(st.doc),
					availableFonts: await ctx.listAvailableFonts(40, true),
					selectedObjects: ctx.getSelectedObjects(),
					hasHeaderFooter: Boolean(st.lastHeaderFooterResult?.rules?.length),
					outlineCount: Array.isArray(st.doc.outlines) ? st.doc.outlines.length : 0,
					...(images.length ? { images } : {}),
					...(attachments.length ? { attachments } : {}),
					...(Array.isArray(st.doc.importedSignatures) && st.doc.importedSignatures.length ? { importedSignatures: st.doc.importedSignatures } : {}),
				},
			};
		},
	},
	{
		name: "read_pages_text",
		label: () => "读取文本",
		description: "按页码范围读取文档纯文本；超长结果会自动缓存，可用read_content分段续读或检索。",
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
			const end = Math.max(start, Math.min(st.doc.pageCount, clampPage(args.endPage, st.doc.pageCount, start)));
			const count = end - start + 1;
			if (count === 1) {
				const rawBatch = await ctx.callWASM("ofdgoPagesText", start - 1, end - 1, { perPage: true });
				const pageTexts = Array.isArray(rawBatch)
					? rawBatch
					: Array.isArray(rawBatch?.texts)
						? rawBatch.texts
						: Array.isArray(rawBatch?.pages)
							? rawBatch.pages
							: [String(rawBatch || "")];
				const firstEntry = pageTexts[0];
				const text = firstEntry && typeof firstEntry === "object" ? String(firstEntry.text ?? "") : String(firstEntry ?? "");
				return {
					detail: `第${start}页`,
					result: { totalPages: st.doc.pageCount, truncated: false, pages: [{ page: start, text }] },
				};
			}
			const budget = ctx.getBudget?.() || computeModelBudget(null);
			const collectLimit = Math.min(MULTI_PAGE_COLLECT_CHAR_LIMIT, Math.max(64000, budget.stepToolTokens * 4));
			const rawBatch = await ctx.callWASM("ofdgoPagesText", start - 1, end - 1, { perPage: true, collectLimit });
			const rawObj = rawBatch && typeof rawBatch === "object" && !Array.isArray(rawBatch) ? rawBatch : null;
			const pageTexts = Array.isArray(rawBatch)
				? rawBatch
				: Array.isArray(rawObj?.texts)
					? rawObj.texts
					: Array.isArray(rawObj?.pages)
						? rawObj.pages
						: [String(rawBatch || "")];
			const availableCount = Math.min(count, pageTexts.length);
			const backendTruncated = Boolean(rawObj?.truncated || availableCount < count);
			const pages = [];
			let collected = 0;
			let truncated = false;
			let nextPage = 0;
			for (let idx = 0; idx < availableCount; idx++) {
				const p = start + idx;
				const entry = pageTexts[idx];
				const text = entry && typeof entry === "object" ? String(entry.text ?? "") : String(entry ?? "");
				if (pages.length > 0 && collected + text.length > collectLimit) {
					truncated = true;
					nextPage = p;
					break;
				}
				pages.push({ page: p, text });
				collected += text.length;
			}
			if (!truncated && backendTruncated && pages.length < count) {
				truncated = true;
				nextPage = Number(rawObj?.nextPage) > 0 ? Number(rawObj.nextPage) : start + pages.length;
			}
			const readEnd = pages.length ? pages[pages.length - 1].page : start;
			return {
				detail: start === readEnd ? `第${start}页` : `第${start}-${readEnd}页`,
				result: { totalPages: st.doc.pageCount, truncated, ...(nextPage ? { nextPage } : {}), pages },
			};
		},
	},
	{
		name: "read_content",
		label: a => a?.query ? "检索缓存" : "读取缓存",
		description: "按contentId无损分段续读或检索已缓存的大文本（含超长用户输入、被截断的工具输出或已折叠的历史工具结果）。支持按offset/limit续读，或按query关键词/正则直接定位命中片段与精确offset。",
		parameters: {
			type: "object",
			properties: {
				id: { type: "string", description: "缓存ID（如input_1、out_1、fold_1）" },
				offset: { type: "integer", description: "起始字符偏移（0基），默认0" },
				limit: { type: "integer", description: "期望读取字符数上限，受当前模型单次安全预算自动限制" },
				query: { type: "string", description: "可选关键词或正则；传入后直接返回命中上下文与精确offset" },
				regex: { type: "boolean", description: "query是否按正则解析，默认false" },
				caseSensitive: { type: "boolean", description: "query是否区分大小写，默认false" },
				maxMatches: { type: "integer", description: "检索最多返回命中数，默认20，最大40" },
			},
			required: ["id"],
		},
		async run(ctx, args) {
			const id = String(args.id || args.contentId || "").trim();
			if (!id) throw new Error("缺少缓存ID");
			const entry = ctx.readContent?.(id);
			if (!entry) throw new Error(`未找到缓存内容：${id}（可能已过期或清空）`);
			const budget = ctx.getBudget?.() || computeModelBudget(null);
			const maxTokens = Math.max(512, budget.singleToolTokens - 200);
			const text = entry.text;
			const total = entry.totalChars;
			const start = safeCharBoundary(text, Math.max(0, Math.min(total, Math.trunc(Number(args.offset) || 0))));
			const query = String(args.query || "");
			if (query) {
				const maxMatches = Math.max(1, Math.min(40, Math.trunc(Number(args.maxMatches) || 20)));
				const caseSensitive = Boolean(args.caseSensitive);
				const matches = [];
				let usedTokens = 0;
				let hasMoreMatches = false;
				let nextSearchOffset = 0;
				const pushMatch = (idx, len) => {
					const winStart = safeCharBoundary(text, Math.max(0, idx - 120));
					const winEnd = safeCharBoundary(text, Math.min(total, idx + Math.min(len, 400) + 120));
					const snippet = text.slice(winStart, winEnd);
					const cost = estimateTokens(snippet) + 24;
					if (matches.length > 0 && (matches.length >= maxMatches || usedTokens + cost > maxTokens)) {
						hasMoreMatches = true;
						nextSearchOffset = idx;
						return false;
					}
					matches.push({ offset: idx, matchLength: len, snippet });
					usedTokens += cost;
					return true;
				};
				if (args.regex) {
					let re;
					try { re = new RegExp(query, caseSensitive ? "g" : "gi"); } catch (err) { throw new Error(`无效正则：${err.message || err}`); }
					re.lastIndex = start;
					let m;
					while ((m = re.exec(text)) !== null) {
						if (!pushMatch(m.index, m[0].length)) break;
						if (m[0].length === 0) re.lastIndex++;
					}
				} else {
					const haystack = caseSensitive ? text : text.toLowerCase();
					const needle = caseSensitive ? query : query.toLowerCase();
					let pos = start;
					while (pos < total) {
						const idx = haystack.indexOf(needle, pos);
						if (idx < 0) break;
						if (!pushMatch(idx, needle.length)) break;
						pos = idx + Math.max(1, needle.length);
					}
				}
				return {
					detail: `共${matches.length}处`,
					passthrough: true,
					result: {
						contentId: entry.id,
						source: entry.source,
						totalChars: total,
						query,
						matchCount: matches.length,
						hasMoreMatches,
						...(nextSearchOffset ? { nextSearchOffset } : {}),
						matches,
					},
				};
			}
			if (start >= total) {
				return {
					detail: "已读完",
					passthrough: true,
					result: {
						contentId: entry.id,
						source: entry.source,
						totalChars: total,
						returnedRange: [total, total],
						nextOffset: total,
						remainingChars: 0,
						hasMore: false,
						content: "",
					},
				};
			}
			let end = sliceEndByTokens(text, start, maxTokens);
			const reqLimit = parsePositiveInt(args.limit);
			if (reqLimit > 0) {
				const capped = safeCharBoundary(text, Math.min(total, start + Math.max(200, reqLimit)));
				if (capped < end) end = capped;
			}
			if (end <= start) {
				const code = text.charCodeAt(start);
				end = Math.min(total, start + (code >= 0xD800 && code <= 0xDBFF ? 2 : 1));
			}
			return {
				detail: `共${end - start}字`,
				passthrough: true,
				result: {
					contentId: entry.id,
					source: entry.source,
					totalChars: total,
					returnedRange: [start, end],
					nextOffset: end,
					remainingChars: Math.max(0, total - end),
					hasMore: end < total,
					content: text.slice(start, end),
				},
			};
		},
	},
	{
		name: "search_text",
		label: () => "检索文本",
		description: "全文关键词或正则检索，返回命中页码、对象ID、片段与毫米坐标框。",
		parameters: {
			type: "object",
			properties: {
				query: { type: "string", description: "关键词或正则" },
				regex: { type: "boolean" },
				caseSensitive: { type: "boolean" },
				limit: { type: "integer", description: "最多返回条数，默认80" },
			},
			required: ["query"],
		},
		async run(ctx, args) {
			const st = ctx.requireDoc();
			const query = String(args.query || "");
			if (!query) throw new Error("缺少关键词");
			const limit = Math.max(1, Math.min(500, Math.trunc(Number(args.limit) || 80)));
			const opts = { regex: Boolean(args.regex), caseSensitive: Boolean(args.caseSensitive), wholeWord: false, crossLine: true };
			const raw = await ctx.callWASM("ofdgoSearchPages", 0, st.doc.pageCount, query, limit, opts);
			const list = Array.isArray(raw) ? raw : [];
			const matches = list.map(m => {
				const b = m.boxes?.[0];
				const partIDs = Array.isArray(m.objectIDs) && m.objectIDs.length
					? [...new Set(m.objectIDs.map(id => String(id || "").trim()).filter(Boolean))]
					: Array.isArray(m.parts)
					? [...new Set(m.parts.map(p => String(p?.id || "").trim()).filter(Boolean))]
					: [];
				const objectID = String(m.objectID || "").trim() || String(m.id || "").trim() || partIDs[0] || "";
				const inTemplate = objectID.startsWith("template:") || partIDs.some(id => id.startsWith("template:"));
				return {
					page: (m.page ?? 0) + 1,
					...(objectID ? { objectID } : {}),
					...(partIDs.length > 1 ? { objectIDs: partIDs } : {}),
					...(inTemplate ? { inTemplate: true } : {}),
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
		description: "列出指定页全部可编辑对象（含正文、template:模板页对象、复合图元、批注与电子签章）及摘要属性；传parentID可展开指定模板（如\"template:1\"）、复合图元或批注内部子对象。",
		parameters: {
			type: "object",
			properties: {
				page: { type: "integer", description: "页码，默认当前页" },
				parentID: { type: "string", description: "可选父容器ID（传\"template:<id>\"列出指定模板对象，或传复合图元/批注ID列出内部子对象，如\"45\"、\"template:1/0\"）" },
				kind: { type: "string", enum: ["all", "text", "table", "shape", "image", "barcode", "composite", "annotation", "signature"], description: "筛选对象类型，默认all" },
				offset: { type: "integer", description: "分页偏移，默认0" },
				limit: { type: "integer", description: "返回条数上限，默认120，最大500" },
			},
		},
		async run(ctx, args) {
			const st = ctx.requireDoc();
			const page = clampPage(args.page, st.doc.pageCount, st.pageIndex + 1);
			const parentID = String(args.parentID || "").trim();
			const filter = String(args.kind || "all").toLowerCase();
			const offset = Math.max(0, Math.trunc(Number(args.offset) || 0));
			const limit = Math.max(1, Math.min(500, Math.trunc(Number(args.limit) || 120)));
			const listOpts = { lite: true, kind: filter, offset, limit };
			if (parentID) listOpts.parentID = parentID;
			const res = await ctx.callWASM("ofdgoListPageObjects", page - 1, listOpts);
			const rawList = Array.isArray(res?.objects) ? res.objects : [];
			const total = typeof res?.total === "number" ? res.total : rawList.length;
			const hasMore = typeof res?.hasMore === "boolean" ? res.hasMore : (offset + rawList.length < total);
			const slice = rawList.map(describePageObject);
			return {
				detail: `共${total}项`,
				result: {
					page,
					...(parentID ? { parentID } : {}),
					...(st.editing ? {} : { readOnly: true }),
					total,
					offset,
					count: slice.length,
					hasMore,
					objects: slice,
				},
			};
		},
	},
	{
		name: "get_object_detail",
		label: () => "详查对象",
		description: "按对象ID查询指定页对象的完整未截断详情（含能力、容器/模板来源、旋转角、透明度、虚线/渐变/图案/边框/链接、富文本runs与排版、表格全量矩阵、条码参数、图片裁剪框及签章元数据），可选读取对象动作列表。",
		parameters: {
			type: "object",
			properties: {
				page: { type: "integer", description: "页码（1基），默认当前页" },
				id: { type: "string", description: "单个对象ID" },
				ids: { type: "array", items: { type: "string" }, description: "批量查询对象ID数组（最多20项）" },
				includeActions: { type: "boolean", description: "是否同时查询对象点击动作列表，默认false" },
			},
		},
		async run(ctx, args) {
			ctx.requireDoc();
			await ctx.ensureFullSource();
			const st = ctx.getState();
			const page = clampPage(args.page, st.doc.pageCount, st.pageIndex + 1);
			const pageIdx = page - 1;
			const targetIDs = [];
			if (Array.isArray(args.ids)) {
				for (const v of args.ids) {
					const s = String(v || "").trim();
					if (s && !targetIDs.includes(s)) targetIDs.push(s);
				}
			}
			const singleID = String(args.id || "").trim();
			if (singleID && !targetIDs.includes(singleID)) targetIDs.unshift(singleID);
			if (!targetIDs.length) throw new Error("缺少对象ID");
			const limitedIDs = targetIDs.slice(0, 20);
			const det = await ctx.callWASM("ofdgoObjectDetail", pageIdx, limitedIDs);
			const rawObjs = Array.isArray(det?.objects) ? det.objects : [];
			const pages = st.doc?.pages || [];
			const docFontNames = new Map((st.doc?.fonts || []).map(f => [String(f.id || ""), String(f.fontName || f.name || f.id || "")]));
			const details = [];
			for (const o of rawObjs) {
				const kind = classifyPageObject(o);
				const item = {
					id: o.id,
					kind,
					x: roundMM(o.x),
					y: roundMM(o.y),
					width: roundMM(o.width),
					height: roundMM(o.height),
				};
				const caps = summarizeObjectCapabilities(o.capabilities);
				if (caps) item.capabilities = caps;
				if (o.scoped) item.scoped = true;
				if (o.parent) item.parent = String(o.parent);
				if (o.template || (typeof o.id === "string" && o.id.startsWith("template:"))) {
					item.inTemplate = true;
					if (o.template) item.templateID = String(o.template);
				}
				if (o.angle !== undefined && Number.isFinite(Number(o.angle))) item.angle = roundMM(o.angle);
				if (o.alpha !== undefined && Number.isFinite(Number(o.alpha))) {
					const alpha = Math.max(0, Math.min(255, Math.trunc(Number(o.alpha))));
					item.alpha = alpha;
					item.opacity = Math.round(alpha / 255 * 1000) / 1000;
				}
				if (o.alphaMixed) item.alphaMixed = true;
				const fillGrad = formatGradientDetail(o.fillGradient);
				if (fillGrad) item.fillGradient = fillGrad;
				const strokeGrad = formatGradientDetail(o.strokeGradient);
				if (strokeGrad) item.strokeGradient = strokeGrad;
				const fillPat = formatPatternDetail(o.fillPattern);
				if (fillPat) item.fillPattern = fillPat;
				const strokePat = formatPatternDetail(o.strokePattern);
				if (strokePat) item.strokePattern = strokePat;
				if (Number(o.linkCount) > 0) item.linkCount = Math.trunc(Number(o.linkCount));
				const linkDetail = formatObjectLinkDetail(o.link, pages);
				if (linkDetail) item.link = linkDetail;
				if ((kind === "composite" || kind === "annotation") && o.capabilities?.children) item.hasChildren = true;
				if (kind === "richText") {
					const snap = await ctx.callWASM("ofdgoGetRichText", pageIdx, o.id, false).catch(() => null);
					const model = snap && !snap.unsupported ? (snap.model || (Array.isArray(snap.runs) ? snap : null)) : o.richText;
					const runs = Array.isArray(model?.runs) ? model.runs : [];
					item.text = runs.map(r => r?.text || "").join("") || String(o.text || "");
					item.runs = runs.map(r => {
						const f = r?.format || {};
						const outRun = { text: String(r?.text || "") };
						if (f.font) {
							outRun.fontID = String(f.font);
							if (docFontNames.has(String(f.font))) outRun.fontName = docFontNames.get(String(f.font));
						}
						if (f.size) outRun.fontSize = mmToPt(f.size);
						if (f.color) outRun.color = f.color;
						if (f.background) outRun.background = f.background;
						if (f.bold) outRun.bold = true;
						if (f.italic) outRun.italic = true;
						if (f.underline) outRun.underline = true;
						if (f.strikeout) outRun.strikeout = true;
						return outRun;
					});
					if (model?.layout) {
						item.layout = {
							align: model.layout.align || "left",
							wrap: model.layout.wrap !== false,
							lineHeight: model.layout.lineHeight ? mmToPt(model.layout.lineHeight) : 0,
							letterSpacing: model.layout.letterSpacing ? mmToPt(model.layout.letterSpacing) : 0,
						};
					}
					if (snap?.frame?.width) item.frameWidth = roundMM(snap.frame.width);
				} else if (kind === "text") {
					item.text = String(o.text || "");
					if (o.font) item.fontID = String(o.font);
					if (o.fontName) item.fontName = String(o.fontName);
					if (o.size) item.fontSize = mmToPt(o.size);
					if (o.color) item.color = o.color;
					if (o.align) item.align = o.align;
					const lh = o.paragraphHeight || o.lineHeight;
					if (lh) item.lineHeight = mmToPt(lh);
					if (o.bold) item.bold = true;
					if (o.italic) item.italic = true;
				} else if (kind === "table") {
					const { rows, cols, matrix, merges } = buildTableMatrix(o.table);
					item.rows = rows;
					item.cols = cols;
					item.colWidths = (o.table?.colWidths || []).map(w => roundMM(w));
					item.cells = matrix;
					item.merges = merges;
				} else if (kind === "path") {
					if (o.shape) item.shape = o.shape;
					if (o.geometry) item.geometry = roundBox(o.geometry);
					if (o.oriented?.kind && o.oriented?.box) item.oriented = { kind: String(o.oriented.kind), box: roundBox(o.oriented.box) };
					if (o.fill !== undefined) item.fill = Boolean(o.fill);
					if (o.fillColor) item.fillColor = o.fillColor;
					if (o.stroke !== undefined) item.stroke = Boolean(o.stroke);
					if (o.strokeColor) item.strokeColor = o.strokeColor;
					if (o.lineWidth) item.lineWidth = roundMM(o.lineWidth);
					if (o.dashPattern) item.dashPattern = String(o.dashPattern);
					if (Number(o.dashOffset)) item.dashOffset = roundMM(o.dashOffset);
					if (o.cap) item.cap = String(o.cap);
					if (o.join) item.join = String(o.join);
				} else if (kind === "image") {
					if (o.imageResource) item.resourceID = String(o.imageResource);
					if (Number(o.imageWidth) > 0 && Number(o.imageHeight) > 0) {
						item.pixelWidth = Math.trunc(Number(o.imageWidth));
						item.pixelHeight = Math.trunc(Number(o.imageHeight));
					}
					if (o.imageBounds) item.imageBounds = roundBox(o.imageBounds);
					if (o.cropped !== undefined) item.cropped = Boolean(o.cropped);
					else if (o.imageBounds) item.cropped = ["x", "y", "width", "height"].some(k => Math.abs((Number(o[k]) || 0) - (Number(o.imageBounds[k]) || 0)) > 1e-4);
					const border = formatObjectBorderDetail(o);
					if (border) item.borderStyle = border;
				} else if (kind === "barcode") {
					const bc = formatBarcodeInfo(o.barcode);
					if (bc) item.barcode = bc;
				} else if (kind === "signature") {
					if (o.sealName) item.sealName = String(o.sealName);
					if (o.sealType) item.sealType = String(o.sealType);
					if (o.cropped !== undefined) item.cropped = Boolean(o.cropped);
					if (o.imageBounds) item.imageBounds = roundBox(o.imageBounds);
					if (o.clip) item.clip = roundBox(o.clip);
					if (o.canSaveImage) item.canSaveImage = true;
				} else if (kind === "annotation") {
					if (o.annotationType) item.annotationType = String(o.annotationType);
					if (o.remark) item.remark = String(o.remark);
					if (o.creator) item.creator = String(o.creator);
				} else if (o.text) {
					item.text = String(o.text);
				}
				if (args.includeActions && kind !== "signature" && kind !== "annotation") {
					const rawActions = await ctx.callWASM("ofdgoActionList", "object", pageIdx, o.id, []).catch(() => null);
					if (Array.isArray(rawActions)) item.actions = rawActions.map(a => formatObjectActionDetail(a, pages)).filter(Boolean);
				}
				details.push(item);
			}
			const hitSet = new Set(details.map(item => String(item.id || "")));
			const missingIDs = limitedIDs.filter(id => !hitSet.has(id));
			if (!details.length) throw new Error("未找到指定对象");
			return {
				detail: `共${details.length}项`,
				result: { page, count: details.length, objects: details, ...(missingIDs.length ? { missingIDs } : {}) },
			};
		},
	},
	{
		name: "edit_paragraph",
		label: a => (!a?.action || a.action === "list") ? "识别段落" : "改写段落",
		description: "面向外部导入PDF/OFD散行文字（含正文与template:模板页散行）的智能段落识别与原地改写：action=list探测指定页聚合逻辑段落及成员ID列表；action=update按完整段落原地重排提交并默认顺延同栏下方内容防叠字（无需删除散行重建）。",
		parameters: {
			type: "object",
			properties: {
				action: { type: "string", enum: ["list", "update"], description: "list识别段落，update原地改写段落" },
				page: { type: "integer", description: "页码（1基），默认当前页" },
				paragraphIndex: { type: "integer", description: "update时可选指定list返回的1基段落序号（与ids二选一）" },
				ids: { type: "array", items: { type: "string" }, description: "update时的段落成员对象ID列表（可从list获得）" },
				text: { type: "string", description: "update时的新段落纯文本（text与runs二选一）" },
				runs: RICH_RUNS_SCHEMA,
				font: { type: "string", description: "可选覆盖字体名" },
				fontSize: { type: "number", description: "可选覆盖字号pt" },
				color: { type: "string", description: "可选覆盖颜色（支持#RRGGBB或#RRGGBBAA）" },
				bold: { type: "boolean" },
				italic: { type: "boolean" },
				underline: { type: "boolean" },
				strikeout: { type: "boolean" },
				align: { type: "string", enum: ["left", "center", "right", "justify"] },
				lineHeight: { type: "number", description: "可选行距pt，传0恢复自动" },
				frameWidth: { type: "number", description: "可选段落框宽度mm" },
				shiftFollowing: { type: "boolean", description: "内容行数变化时是否自动顺延下方同栏内容防叠字，默认true" },
			},
			required: ["action"],
		},
		async run(ctx, args) {
			const act = String(args.action || "list");
			if (act === "list") {
				ctx.requireDoc();
				await ctx.ensureFullSource?.();
			} else {
				ctx.requireDoc();
				await ctx.ensureEditing();
			}
			const st = ctx.getState();
			const page = clampPage(args.page, st.doc.pageCount, st.pageIndex + 1);
			const pageIdx = page - 1;
			const detected = await ctx.callWASM("ofdgoDetectParagraphs", pageIdx);
			const list = Array.isArray(detected) ? detected : [];
			if (act === "list") {
				const paragraphs = list.map((p, idx) => {
					const ids = Array.isArray(p.ids) ? p.ids : [];
					return {
						paragraphIndex: idx + 1,
						ids,
						...(ids.some(id => typeof id === "string" && id.startsWith("template:")) ? { inTemplate: true } : {}),
						lineCount: Number(p.lineCount) || 1,
						align: p.align || "left",
						reflow: Boolean(p.reflow),
						bounds: p.bounds ? { x: roundMM(p.bounds.x), y: roundMM(p.bounds.y), width: roundMM(p.bounds.width), height: roundMM(p.bounds.height) } : null,
						text: (p.model?.runs || []).map(r => r?.text || "").join(""),
					};
				});
				return { detail: `共${paragraphs.length}段`, result: { page, total: paragraphs.length, paragraphs } };
			}
			if (act !== "update") throw new Error(`不支持的段落操作：${act}`);
			let target = null;
			const argIDs = Array.isArray(args.ids) ? args.ids.map(v => String(v || "").trim()).filter(Boolean) : [];
			if (Number(args.paragraphIndex) > 0) {
				target = list[Math.trunc(Number(args.paragraphIndex)) - 1] || null;
			} else if (argIDs.length) {
				target = list.find(p => Array.isArray(p.ids) && p.ids.length && argIDs.every(id => p.ids.includes(id))) || null;
			}
			const commitIDs = argIDs.length ? argIDs : (Array.isArray(target?.ids) ? target.ids : []);
			if (!commitIDs.length) throw new Error("未找到指定段落，请先调用edit_paragraph(action=list)获取段落序号或ID列表");
			const baseModel = target?.model || { runs: [], layout: { autoBidi: true, wrap: true, align: "left" } };
			const binder = makeRichTextFontBinder(ctx);
			const newFontRef = args.font ? await binder.bind(args.font) : "";
			const fallbackFont = newFontRef || baseModel.runs?.[0]?.format?.font || await binder.bind("");
			const firstFmt = baseModel.runs?.[0]?.format || { font: fallbackFont, size: ptToMM(10.5), color: "#000000", bold: false, italic: false, underline: false, strikeout: false, shadow: false, background: "" };
			const patchFmt = fmt => ({
				...fmt,
				font: newFontRef || fmt.font || fallbackFont,
				size: args.fontSize ? ptToMM(args.fontSize) : fmt.size,
				color: args.color ? String(args.color) : fmt.color,
				bold: typeof args.bold === "boolean" ? args.bold : fmt.bold,
				italic: typeof args.italic === "boolean" ? args.italic : fmt.italic,
				underline: typeof args.underline === "boolean" ? args.underline : fmt.underline,
				strikeout: typeof args.strikeout === "boolean" ? args.strikeout : fmt.strikeout,
			});
			const rt = {
				autoWidth: false,
				runs: [],
				layout: { ...(baseModel.layout || { autoBidi: true, wrap: true }) },
			};
			if (Array.isArray(args.runs) && args.runs.length) {
				rt.runs = await buildRichRuns(args.runs, patchFmt(firstFmt), binder);
			} else if (args.text !== undefined) {
				rt.runs = [{ text: normalizeModelText(String(args.text)), format: patchFmt(firstFmt) }];
			} else {
				rt.runs = (baseModel.runs || []).map(r => ({ ...r, format: patchFmt(r.format || firstFmt) }));
			}
			if (!rt.runs.length) throw new Error("缺少有效段落内容");
			if (args.align) rt.layout.align = String(args.align);
			if (args.lineHeight !== undefined) rt.layout.lineHeight = Number(args.lineHeight) > 0 ? ptToMM(args.lineHeight) : 0;
			let bounds = target?.bounds || null;
			if (!bounds) {
				const detailRes = await ctx.callWASM("ofdgoObjectDetail", pageIdx, commitIDs).catch(() => null);
				const items = Array.isArray(detailRes?.objects) ? detailRes.objects : [];
				if (items.length) {
					let minX = Infinity, minY = Infinity, maxX = -Infinity, maxY = -Infinity;
					for (const obj of items) {
						const ox = Number(obj?.x), oy = Number(obj?.y), ow = Number(obj?.width), oh = Number(obj?.height);
						if (Number.isFinite(ox) && Number.isFinite(oy) && Number.isFinite(ow) && Number.isFinite(oh)) {
							if (ox < minX) minX = ox;
							if (oy < minY) minY = oy;
							if (ox + ow > maxX) maxX = ox + ow;
							if (oy + oh > maxY) maxY = oy + oh;
						}
					}
					if (Number.isFinite(minX) && Number.isFinite(minY)) {
						bounds = { x: minX, y: minY, width: Math.max(10, maxX - minX), height: Math.max(4, maxY - minY) };
					}
				}
			}
			if (!bounds) throw new Error("未找到指定段落对象，请先调用edit_paragraph(action=list)定位");
			const frame = {
				x: Number(bounds.x) || 0,
				y: Number(bounds.y) || 0,
				width: Math.max(10, Number(args.frameWidth) || Number(bounds.width) || 170),
				height: Math.max(4, Number(bounds.height) || 10),
			};
			const shiftFollowing = args.shiftFollowing !== false;
			const checkText = rt.runs.map(r => r.text || "").join("");
			const ok = await commitWithFontRecovery(
				ctx,
				"ofdgoCommitParagraph",
				[pageIdx, commitIDs, JSON.stringify(rt), frame, binder.payload(), shiftFollowing],
				4,
				checkText,
				{ index: pageIdx, paragraphIDs: commitIDs }
			);
			if (!ok) throw new Error("改写段落失败");
			const createdID = ctx.getState().lastChangedIDs?.[0] || commitIDs[0];
			await ctx.navigatePage(pageIdx);
			return { detail: `第${page}页`, result: await describeCreatedObject(ctx, pageIdx, { shiftFollowing }, createdID) };
		},
	},
	{
		name: "manage_invoice",
		label: a => ({ create: "新建发票", patch: "修改发票", set: "更新发票", bind: "绑定票面", generate: "生成票面", sync: "同步票面" }[a?.action] || "编辑发票"),
		description: "创建或原地编辑OFD结构化电子发票并同步票面：create新建发票（默认同步生成票面页）；set按规范字段原地更新并同步票面；patch按facts的nodePath精准修补叶节点；bind设置或自动匹配票面文字图元绑定；generate生成标准票面页；sync将发票数据同步回已绑定票面。修改前先调get_invoices查看字段与现有绑定；若无票面绑定或同步提示缺少绑定，可先用list_page_objects定位对应页文字objectID，再在set/patch中同时传入bindings或先调bind绑定后同步（也可传synchronize:false仅改结构化数据）。",
		parameters: {
			type: "object",
			properties: {
				action: { type: "string", enum: ["create", "set", "patch", "bind", "generate", "sync"], description: "发票操作类型" },
				invoiceIndex: { type: "integer", description: "目标发票序号（1基，默认1；用于set/patch/bind/generate/sync）" },
				kind: { type: "string", description: "create可选票种（默认einv）" },
				standard: { type: "string", description: "create可选标准（默认e-invoice）" },
				version: { type: "string", description: "create可选版本（默认0.3）" },
				number: { type: "string", description: "发票号码" },
				code: { type: "string", description: "发票代码" },
				date: { type: "string", description: "开票日期（如2026-06-01）" },
				currency: { type: "string", description: "币种（默认CNY）" },
				amount: { type: "string", description: "不含税金额原文（如1000.00）" },
				taxAmount: { type: "string", description: "税额原文（如60.00）" },
				totalAmount: { type: "string", description: "价税合计原文（如1060.00）" },
				remarks: { type: "string", description: "备注" },
				buyer: {
					type: "object",
					description: "购买方信息",
					properties: {
						name: { type: "string" }, taxId: { type: "string" }, address: { type: "string" },
						phone: { type: "string" }, bank: { type: "string" }, account: { type: "string" },
					},
				},
				seller: {
					type: "object",
					description: "销售方信息",
					properties: {
						name: { type: "string" }, taxId: { type: "string" }, address: { type: "string" },
						phone: { type: "string" }, bank: { type: "string" }, account: { type: "string" },
					},
				},
				items: {
					type: "array",
					description: "商品或服务明细行列表",
					items: {
						type: "object",
						properties: {
							name: { type: "string" }, specification: { type: "string" }, unit: { type: "string" },
							quantity: { type: "string" }, unitPrice: { type: "string" }, amount: { type: "string" },
							taxRate: { type: "string" }, taxAmount: { type: "string" },
						},
					},
				},
				changes: {
					type: "array",
					description: "patch操作专用：按fact的nodePath原地修补叶节点",
					items: {
						type: "object",
						properties: {
							nodePath: { type: "string" },
							value: { type: "string" },
							nil: { type: "boolean" },
							delete: { type: "boolean" },
						},
						required: ["nodePath"],
					},
				},
				bindings: {
					type: "array",
					description: "票面文字图元绑定（用于bind，或在set/patch中一并绑定并同步票面）",
					items: {
						type: "object",
						properties: {
							field: { type: "string", description: "字段键名（如buyer.name/seller.name/number/date/totalAmount/items.name/facts.0）" },
							item: { type: "integer", description: "明细行0基序号（主表字段省略）" },
							page: { type: "integer", description: "目标页码（1基）" },
							objectID: { type: "string", description: "页面文字对象ID" },
						},
						required: ["field", "page", "objectID"],
					},
				},
				autoMatch: { type: "boolean", description: "按双向唯一原则自动匹配未绑定票面图元（用于bind，或在set/patch时辅助绑定）" },
				replaceBindings: { type: "boolean", description: "bind专用：是否覆盖现有全部绑定（默认false合并）" },
				synchronize: { type: "boolean", description: "set/patch后是否自动同步票面绑定文字，默认true" },
				generatePage: { type: "boolean", description: "create时是否同时生成发票信息页，默认true" },
				font: { type: "string", description: "create/generate票面使用的字体名" },
				fontSize: { type: "number", description: "create/generate票面字号pt（默认10）" },
				pageWidth: { type: "number", description: "create/generate票面宽度mm（默认210）" },
				pageHeight: { type: "number", description: "create/generate票面高度mm（默认297）" },
				margin: { type: "number", description: "create/generate票面边距mm（默认15）" },
			},
			required: ["action"],
		},
		async run(ctx, args) {
			const act = String(args.action || "");
			if (act === "create" && !ctx.getState().doc) {
				await ctx.createBlankDocument("电子发票", Number(args.pageWidth) > 20 ? Number(args.pageWidth) : 210, Number(args.pageHeight) > 20 ? Number(args.pageHeight) : 297);
			}
			ctx.requireDoc();
			await ctx.ensureEditing();
			const buildParty = (base, patch) => {
				if (!patch || typeof patch !== "object") return base || {};
				const out = { ...(base || {}) };
				for (const k of ["name", "taxId", "address", "phone", "bank", "account"]) {
					if (patch[k] !== undefined) out[k] = String(patch[k]);
				}
				return out;
			};
			const buildItems = list => list.filter(it => it && typeof it === "object").map(it => {
				const row = {};
				for (const k of ["name", "specification", "unit", "quantity", "unitPrice", "amount", "taxRate", "taxAmount"]) {
					if (it[k] !== undefined) row[k] = String(it[k]);
				}
				return row;
			});
			const prepareLayoutAndFont = async () => {
				const font = await ctx.resolveFont(args.font || "", { needBytes: !args.font });
				if (!nativeHost && !font.fontID && !font.bytes) throw missingFontError();
				const layout = {
					font: font.fontID || "",
					fontSize: args.fontSize ? ptToMM(args.fontSize) : 3.5,
					pageWidth: Number(args.pageWidth) > 20 ? Number(args.pageWidth) : 210,
					pageHeight: Number(args.pageHeight) > 20 ? Number(args.pageHeight) : 297,
					margin: Number(args.margin) > 0 ? Number(args.margin) : 15,
				};
				return { layout, fontData: font.bytes ? await bytesToBase64Async(font.bytes) : undefined };
			};
			const st = ctx.getState();
			const scope = {
				documentIndex: st.doc?.documentIndex || 0,
				version: st.doc?.documentVersion || "",
				revision: st.editorInfo?.revision,
			};
			if (act === "create") {
				const listed = await ctx.callWASM("ofdgoInvoices").catch(() => ({}));
				const formats = Array.isArray(listed?.formats) ? listed.formats : [];
				const defFmt = formats.find(f => f?.create && f.kind === "einv") || formats.find(f => f?.create) || { kind: "einv", standard: "e-invoice", version: "0.3" };
				const invoice = {
					kind: String(args.kind || defFmt.kind || "einv"),
					standard: String(args.standard || defFmt.standard || "e-invoice"),
					version: String(args.version || defFmt.version || "0.3"),
					buyer: buildParty({}, args.buyer),
					seller: buildParty({}, args.seller),
				};
				for (const k of ["number", "code", "date", "currency", "amount", "taxAmount", "totalAmount", "remarks"]) {
					if (args[k] !== undefined) invoice[k] = String(args[k]);
				}
				if (Array.isArray(args.items) && args.items.length) invoice.items = buildItems(args.items);
				const req = { ...scope, operation: "create", invoice, options: {} };
				if (args.generatePage !== false) {
					const { layout, fontData } = await prepareLayoutAndFont();
					req.options.layout = layout;
					if (fontData) req.fontData = fontData;
				}
				const ok = await ctx.changeDocument("ofdgoChangeInvoice", JSON.stringify(req));
				if (!ok) throw new Error("创建电子发票失败");
				const after = ctx.getState();
				await ctx.navigatePage(Math.max(0, (after.doc?.pageCount || 1) - 1));
				return {
					detail: "已创建",
					result: { ok: true, pageCount: after.doc?.pageCount || 1, invoiceResult: after.doc?.invoiceResult || null },
				};
			}
			const listed = await ctx.callWASM("ofdgoInvoices");
			const invoices = Array.isArray(listed?.report?.invoices) ? listed.report.invoices : [];
			if (!invoices.length) throw new Error("当前文档不包含结构化电子发票");
			const targetPos = Math.max(0, Math.min(invoices.length - 1, (Math.trunc(Number(args.invoiceIndex) || 1)) - 1));
			const resolved = resolveInvoiceTarget(invoices, targetPos);
			if (!resolved) throw new Error("无法定位电子发票来源");
			const { invoice: targetInv, source, sourceIndex } = resolved;
			const detail = await ctx.callWASM("ofdgoInvoice", JSON.stringify({ ...scope, source, index: sourceIndex }));
			const digest = String(detail?.digest || "");
			if (!digest) throw new Error("读取电子发票摘要失败");
			const buildNextBindings = async (replace = false) => {
				let next = replace ? [] : (Array.isArray(detail?.bindings) ? detail.bindings : []);
				if (args.autoMatch) {
					const matched = await ctx.callWASM("ofdgoMatchInvoiceBindings", JSON.stringify({ ...scope, source, index: sourceIndex }));
					if (Array.isArray(matched?.bindings) && matched.bindings.length) {
						next = mergeInvoiceBindings(next, matched.bindings, false);
					}
				}
				if (Array.isArray(args.bindings) && args.bindings.length) {
					next = mergeInvoiceBindings(next, normalizeInvoiceBindings(args.bindings, st.doc?.pageCount || 1), true);
				}
				return next;
			};
			if (act === "bind") {
				if (!args.autoMatch && !Array.isArray(args.bindings)) throw new Error("缺少bindings绑定项或autoMatch参数");
				const nextBindings = await buildNextBindings(Boolean(args.replaceBindings));
				const req = { ...scope, operation: "bindings", source, index: sourceIndex, digest, bindings: nextBindings };
				const ok = await ctx.changeDocument("ofdgoChangeInvoice", JSON.stringify(req));
				if (!ok) throw new Error("设置发票票面绑定失败");
				return {
					detail: `共${nextBindings.length}项`,
					result: { ok: true, bindingsCount: nextBindings.length, bindings: nextBindings.slice(0, 40).map(formatInvoiceBinding) },
				};
			}
			const hasInlineBindings = Boolean(args.autoMatch || (Array.isArray(args.bindings) && args.bindings.length));
			let req = { ...scope, operation: act, source, index: sourceIndex, digest };
			if (act === "set") {
				const base = detail?.invoice && typeof detail.invoice === "object" ? { ...detail.invoice } : { ...targetInv };
				for (const k of ["number", "code", "date", "currency", "amount", "taxAmount", "totalAmount", "remarks"]) {
					if (args[k] !== undefined) base[k] = String(args[k]);
				}
				if (args.buyer) base.buyer = buildParty(base.buyer, args.buyer);
				if (args.seller) base.seller = buildParty(base.seller, args.seller);
				if (Array.isArray(args.items)) base.items = buildItems(args.items);
				const synchronize = args.synchronize !== false;
				if (hasInlineBindings) {
					const nextBindings = await buildNextBindings(false);
					req = {
						...scope,
						operation: "batch",
						source,
						index: sourceIndex,
						digest,
						synchronize,
						operations: [
							{ operation: "bindings", bindings: nextBindings },
							{ operation: "set", invoice: base },
						],
					};
				} else {
					req.invoice = base;
					req.synchronize = synchronize;
				}
			} else if (act === "patch") {
				const rawChanges = Array.isArray(args.changes) ? args.changes : [];
				if (!rawChanges.length) throw new Error("缺少patch修改项changes");
				const sourceNodePrefix = typeof source?.nodePath === "string" ? source.nodePath.trim().replace(/\/+$/, "") : "";
				const changes = rawChanges.map(ch => {
					let nodePath = String(ch.nodePath || "").trim();
					if (sourceNodePrefix && nodePath.startsWith(`${sourceNodePrefix}/`)) {
						nodePath = nodePath.slice(sourceNodePrefix.length);
					}
					return {
						source: { nodePath },
						value: ch.value !== undefined ? String(ch.value) : "",
						nil: Boolean(ch.nil),
						delete: Boolean(ch.delete),
						revision: digest,
					};
				});
				const synchronize = args.synchronize !== false;
				if (hasInlineBindings) {
					const nextBindings = await buildNextBindings(false);
					req = {
						...scope,
						operation: "batch",
						source,
						index: sourceIndex,
						digest,
						synchronize,
						operations: [
							{ operation: "bindings", bindings: nextBindings },
							{ operation: "patch", changes },
						],
					};
				} else {
					req.changes = changes;
					req.synchronize = synchronize;
				}
			} else if (act === "generate") {
				const { layout, fontData } = await prepareLayoutAndFont();
				req.layout = layout;
				if (fontData) req.fontData = fontData;
			} else if (act !== "sync") {
				throw new Error(`不支持的发票操作：${act}`);
			}
			const ok = await ctx.changeDocument("ofdgoChangeInvoice", JSON.stringify(req));
			if (!ok) throw new Error("电子发票操作失败");
			const after = ctx.getState();
			if (act === "generate") await ctx.navigatePage(Math.max(0, (after.doc?.pageCount || 1) - 1));
			return {
				detail: `第${targetPos + 1}张`,
				result: { ok: true, pageCount: after.doc?.pageCount || 1, invoiceResult: after.doc?.invoiceResult || null },
			};
		},
	},
	{
		name: "get_outlines",
		label: () => "读取目录",
		description: "读取文档目录大纲树（节点索引路径、标题与目标页码）。",
		parameters: { type: "object", properties: {} },
		async run(ctx) {
			const st = ctx.requireDoc();
			const state = { count: 0, truncated: false };
			const tree = serializeOutlines(st.doc.outlines || [], 0, state);
			return { detail: `共${state.count}项`, result: { outlines: tree, totalNodes: state.count, ...(state.truncated ? { truncated: true } : {}) } };
		},
	},
	{
		name: "get_invoices",
		label: () => "读取发票",
		description: "读取OFD内嵌电子发票的结构化字段、票面绑定、编辑能力与分页明细；需修改非规范叶节点时可传includeFacts:true分页读取原始facts节点路径。",
		parameters: {
			type: "object",
			properties: {
				invoiceIndex: { type: "integer", description: "可选目标发票序号（1基，省略返回全部发票）" },
				itemsOffset: { type: "integer", description: "明细行分页起始偏移，默认0" },
				itemsLimit: { type: "integer", description: "每张发票返回明细条数上限，默认20，最大50" },
				includeFacts: { type: "boolean", description: "是否返回原始XML facts及nodePath，默认false" },
				factsOffset: { type: "integer", description: "facts分页起始偏移，默认0" },
				factsLimit: { type: "integer", description: "facts返回条数上限，默认40，最大100" },
			},
		},
		async run(ctx, args) {
			const st = ctx.requireDoc();
			const data = await ctx.callWASM("ofdgoInvoices");
			const list = Array.isArray(data?.report?.invoices) ? data.report.invoices : [];
			const scope = {
				documentIndex: st.doc?.documentIndex || 0,
				version: st.doc?.documentVersion || "",
				...(st.editing && st.editorInfo?.revision !== undefined ? { revision: st.editorInfo.revision } : {}),
			};
			const targetIdx = parseFiniteInt(args?.invoiceIndex, NaN);
			const positions = Number.isFinite(targetIdx) && list.length
				? [Math.max(0, Math.min(list.length - 1, targetIdx - 1))]
				: list.map((_, i) => i);
			const invoices = new Array(positions.length);
			let cursor = 0;
			const poolSize = Math.min(AI_INVOICE_CONCURRENCY, positions.length);
			await Promise.all(Array.from({ length: poolSize }, async () => {
				while (true) {
					const idx = cursor++;
					if (idx >= positions.length) break;
					const pos = positions[idx];
					const resolved = resolveInvoiceTarget(list, pos);
					let detail = null;
					if (resolved) {
						detail = await ctx.callWASM("ofdgoInvoice", JSON.stringify({ ...scope, source: resolved.source, index: resolved.sourceIndex })).catch(() => null);
					}
					const invModel = detail?.invoice && typeof detail.invoice === "object" ? detail.invoice : list[pos];
					invoices[idx] = summarizeInvoice(invModel, pos + 1, detail, args || {});
				}
			}));
			const issues = Array.isArray(data?.report?.issues) ? data.report.issues.slice(0, 20).map(is => ({ code: is.code, message: is.message, ...(is.field ? { field: is.field } : {}) })) : [];
			return { detail: `共${list.length}项`, result: { count: list.length, invoices, ...(issues.length ? { issues } : {}) } };
		},
	},
	{
		name: "inspect_page_image",
		label: a => (a?.objectID || a?.resourceID) ? "读取图片" : "截取页面",
		visionOnly: true,
		description: "视觉检视文档图像（只读态与编辑态均可用）：默认截取整页高清预览；传入objectID（支持正文图片、template:<id>/<idx>模板图片与signature:...电子签章）或resourceID时直接提取该单张图片或印章的高清图像。",
		parameters: {
			type: "object",
			properties: {
				page: { type: "integer", description: "页码，默认当前页" },
				objectID: { type: "string", description: "可选图片或电子签章对象ID（含template:<id>/<idx>与signature:...，传入时提取高清图像）" },
				resourceID: { type: "string", description: "可选文档图片资源ID（传入时直接提取该图片高清图像；与模板objectID同传时按模板局部资源解析）" },
				dpi: { type: "integer", description: "可选整页截取DPI（96-240），省略按页面尺寸自动计算高清DPI" },
			},
		},
		async run(ctx, args) {
			const st = ctx.requireDoc();
			const pageIdx = clampPage(args.page, st.doc.pageCount, st.pageIndex + 1) - 1;
			const objectID = String(args.objectID || "").trim();
			const resourceID = String(args.resourceID || "").trim();
			if (objectID || resourceID) {
				const inspected = await ctx.callWASM("ofdgoInspectImage", pageIdx, objectID, resourceID, VISION_IMAGE_MAX_DIM, {
					format: "jpg",
					jpegQuality: 85,
					minQuality: 45,
					maxSide: VISION_IMAGE_MAX_SIDE,
					maxBytes: VISION_IMAGE_COMPRESS_THRESHOLD,
					allowJpegFallback: true,
				});
				const data = inspected?.data || inspected;
				const rawBytes = data?.bytes;
				if (!rawBytes?.byteLength) throw new Error("读取图片失败");
				const srcMime = data?.mime === "image/jpg" ? "image/jpeg" : (data?.mime || "image/png");
				const rawBlob = new Blob([rawBytes], { type: srcMime });
				const fitsBudget = rawBlob.size <= VISION_IMAGE_COMPRESS_THRESHOLD && (srcMime === "image/jpeg" || srcMime === "image/png");
				const optimized = fitsBudget
					? { blob: rawBlob, mime: srcMime }
					: await optimizeVisionImageBytes(rawBlob, VISION_IMAGE_COMPRESS_THRESHOLD, VISION_IMAGE_MAX_SIDE, srcMime);
				return {
					detail: resourceID ? `资源${resourceID}` : `第${pageIdx + 1}页`,
					result: {
						mode: "image",
						page: pageIdx + 1,
						objectID: objectID || undefined,
						resourceID: data.resourceID || resourceID,
						format: data.format || "",
						pixelWidth: Number(data.outputWidth || data.pixelWidth) || 0,
						pixelHeight: Number(data.outputHeight || data.pixelHeight) || 0,
					},
					imageBase64: await bytesToBase64Async(optimized.blob, optimized.mime),
					imageMime: optimized.mime,
				};
			}
			const pageInfo = st.doc.pages[pageIdx] || { width: 210, height: 297 };
			const maxSideMM = Math.max(20, Number(pageInfo.width) || 210, Number(pageInfo.height) || 297);
			const autoDPI = Math.max(96, Math.min(200, Math.round(VISION_IMAGE_MAX_DIM / (maxSideMM / 25.4))));
			const dpi = Number(args.dpi) > 0 ? Math.max(96, Math.min(240, Math.round(Number(args.dpi)))) : autoDPI;
			const exported = await ctx.callWASM("ofdgoExportPage", pageIdx, "jpg", dpi, st.renderBackend || "auto", {
				jpegQuality: 85,
				minQuality: 45,
				maxSide: VISION_IMAGE_MAX_DIM,
				maxBytes: VISION_IMAGE_COMPRESS_THRESHOLD,
				allowJpegFallback: true,
			}, null);
			const rawMime = exported?.mime || exported?.blob?.type || "image/jpeg";
			const srcMime = rawMime === "image/jpg" ? "image/jpeg" : rawMime;
			const rawBlob = exported?.blob instanceof Blob
				? exported.blob
				: (ArrayBuffer.isView(exported?.blob) && exported.blob.byteLength
					? new Blob([exported.blob], { type: srcMime })
					: (exported?.bytes?.byteLength ? new Blob([exported.bytes], { type: srcMime }) : null));
			if (!rawBlob?.size) throw new Error("截页失败");
			const fitsBudget = rawBlob.size <= VISION_IMAGE_COMPRESS_THRESHOLD && (srcMime === "image/jpeg" || srcMime === "image/png");
			const optimized = fitsBudget
				? { blob: rawBlob, mime: srcMime }
				: await optimizeVisionImageBytes(rawBlob, VISION_IMAGE_COMPRESS_THRESHOLD, VISION_IMAGE_MAX_SIDE, srcMime);
			return {
				detail: `第${pageIdx + 1}页`,
				result: { mode: "page", page: pageIdx + 1, dpi, width: pageInfo.width, height: pageInfo.height },
				imageBase64: await bytesToBase64Async(optimized.blob, optimized.mime),
				imageMime: optimized.mime,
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
			await ctx.navigatePage(page - 1, args.box, true, true);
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
				title: { type: "string", description: "简洁文档标题，同步用作默认文件名" },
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
		description: "流式自动排版并分页生成标准OFD内容：支持标题、多级标题（默认防孤立、返回真实落位页码并可autoOutline一键同步大纲）、前置自动收敛且默认可点击跳转的toc正文目录、sectionBreak流式分节（独立纸张宽高/边距/页眉页脚）、code代码块、段内runs混排与行内link链接、多风格悬挂缩进与nodes多级嵌套列表、callout提示框（长框自动跨页）、分隔线、跨页续表（多级复合表头headerRows/repeatHeader/autoColWidths自适应列宽/合并单元格/跨页RowSpan拆文续传/富文本混排）、原生矢量svg图与image图片（imageRef/resourceID）、columns卡片分栏、留白、分页与首页/奇偶页不同眉脚（支持{heading}/{heading1}/{author}动态章节变量，分批续排自动刷新总页数）。尺寸单位mm，字号与行距单位pt。",
		parameters: {
			type: "object",
			properties: {
				startPage: { type: "integer", description: "起始页（1基；0或省略为末页；续排紧接上一批时须同时传startPage=endPage与startY=cursorY）" },
				startY: { type: "number", description: "起始纵坐标mm（小于顶边距时按顶边距起始；续排时传上一批返回的cursorY）" },
				marginTop: { type: "number" },
				marginBottom: { type: "number" },
				marginLeft: { type: "number" },
				marginRight: { type: "number" },
				font: { type: "string", description: "默认字体名（从可用字体选用）" },
				fontSize: { type: "number", description: "默认字号pt" },
				lineHeight: { type: "number", description: "默认正文行距pt，0或省略为自动行距；标题块不继承此值" },
				color: { type: "string" },
				autoOutline: { type: "boolean", description: "为true时按本批heading层级与真实页码自动追加写入左侧OFD目录大纲" },
				headerFooter: {
					type: "object",
					description: "可选页眉页脚，支持首页不同与奇偶页不同，文本支持{page}/{total}/{date}/{title}/{author}/{filename}/{heading}/{heading1}/{bates}变量",
					properties: {
						font: { type: "string", description: "眉脚字体名" },
						fontSize: { type: "number", description: "眉脚字号pt" },
						color: { type: "string", description: "眉脚颜色（支持#RRGGBB或#RRGGBBAA）" },
						differentFirst: { type: "boolean", description: "为true时首页单独设置或隐藏眉脚" },
						differentOddEven: { type: "boolean", description: "为true时奇偶页分别使用normal(奇数)与even(偶数)槽位" },
						overlap: { type: "string", enum: ["overlay", "shrink", "overwrite"] },
						pageStart: { type: "integer", description: "起始页码，默认1" },
						pageStyle: { type: "string", enum: ["arabic", "padded", "chinese", "chineseUpper", "romanUpper", "romanLower", "alphaUpper", "alphaLower"] },
						headerLeft: { type: "string" },
						headerCenter: { type: "string" },
						headerRight: { type: "string" },
						footerLeft: { type: "string" },
						footerCenter: { type: "string" },
						footerRight: { type: "string" },
						firstHeaderLeft: { type: "string" },
						firstHeaderCenter: { type: "string" },
						firstHeaderRight: { type: "string" },
						firstFooterLeft: { type: "string" },
						firstFooterCenter: { type: "string" },
						firstFooterRight: { type: "string" },
						evenHeaderLeft: { type: "string" },
						evenHeaderCenter: { type: "string" },
						evenHeaderRight: { type: "string" },
						evenFooterLeft: { type: "string" },
						evenFooterCenter: { type: "string" },
						evenFooterRight: { type: "string" },
						headerLine: { type: "string", enum: ["none", "solid", "dashed", "double"] },
						footerLine: { type: "string", enum: ["none", "solid", "dashed", "double"] },
						batesPrefix: { type: "string" },
						batesStart: { type: "integer" },
						batesDigits: { type: "integer" },
					},
				},
				blocks: {
					type: "array",
					items: {
						type: "object",
						properties: {
							type: { type: "string", enum: ["title", "heading", "paragraph", "list", "callout", "code", "toc", "divider", "table", "svg", "image", "columns", "spacer", "pageBreak", "sectionBreak"] },
							text: { type: "string" },
							runs: FLOW_RUNS_SCHEMA,
							level: { type: "integer", description: "1-3" },
							items: { type: "array", items: { type: "string" } },
							richItems: { type: "array", items: FLOW_RUNS_SCHEMA, description: "富文本混排列表项数组" },
							nodes: {
								type: "array",
								description: "多级嵌套列表节点数组（每项支持text/runs/ordered/listStyle/listStart/children子数组）",
								items: {
									type: "object",
									properties: {
										text: { type: "string" },
										runs: FLOW_RUNS_SCHEMA,
										ordered: { type: "boolean" },
										listStyle: { type: "string", enum: ["bullet", "dash", "decimal", "chinese", "chineseParen"] },
										listStart: { type: "integer" },
										children: { type: "array", items: { type: "object" } },
									},
								},
							},
							ordered: { type: "boolean" },
							listStyle: { type: "string", enum: ["bullet", "dash", "decimal", "chinese", "chineseParen"], description: "列表编号与符号风格（自动悬挂缩进，chinese为一、，chineseParen为（一））" },
							listStart: { type: "integer", description: "有序列表起始序号，默认1" },
							font: { type: "string", description: "该块字体名（可覆盖默认字体）" },
							fontSize: { type: "number", description: "字号pt" },
							bold: { type: "boolean" },
							italic: { type: "boolean" },
							underline: { type: "boolean" },
							strikeout: { type: "boolean" },
							color: { type: "string" },
							align: { type: "string", enum: ["left", "center", "right", "justify", "distributed"] },
							indent: { type: "number", description: "段落为首行缩进mm（两字符约=字号pt×0.706），列表为整体左缩进mm" },
							lineHeight: { type: "number", description: "行距pt，0或省略为自动行距" },
							spaceBefore: { type: "number", description: "段前距mm" },
							spaceAfter: { type: "number", description: "段后距mm" },
							keepWithNext: { type: "boolean", description: "是否与下一块同页防孤立" },
							lineWidth: { type: "number", description: "分隔线宽mm" },
							height: { type: "number", description: "spacer高度mm或svg/image目标高mm" },
							width: { type: "number", description: "svg/image块目标宽mm" },
							svg: { type: "string", description: "完整<svg>源码：需含viewBox，仅用标准图形/path/text/渐变/clipPath/marker，禁用script/foreignObject/外链图，优先原生矢量编译入包" },
							imageRef: { type: "string", description: "image块引用的用户贴图标识（如img_1），与resourceID/sourceTabId互斥" },
							resourceID: { type: "string", description: "image块复用的文档内已有图片资源ID（可从get_document_info或list_page_objects获得）；配合sourceTabId可跨标签借图" },
							sourceTabId: { type: "integer", description: "可选image块来源标签ID，用于从其他已开标签高清借图排版" },
							sourcePage: { type: "integer", description: "配合sourceTabId+objectID时指定的来源页码（1基），默认1" },
							objectID: { type: "string", description: "配合sourceTabId时可选的来源图片/模板图/签章对象ID" },
							caption: { type: "string", description: "svg/image块图注" },
							captionSize: { type: "number", description: "图注字号pt" },
							captionColor: { type: "string", description: "图注颜色（支持#RRGGBB或#RRGGBBAA）" },
							section: {
								type: "object",
								description: "sectionBreak分节后的新页面尺寸、四周边距与本节独立页眉页脚",
								properties: {
									pageWidth: { type: "number", description: "新节页宽mm（如横向A4传297）" },
									pageHeight: { type: "number", description: "新节页高mm（如横向A4传210）" },
									marginTop: { type: "number" },
									marginBottom: { type: "number" },
									marginLeft: { type: "number" },
									marginRight: { type: "number" },
									headerFooter: { type: "object", description: "本节独立页眉页脚（结构同顶层headerFooter）" },
								},
							},
							table: {
								type: "object",
								description: "表格块规范",
								properties: {
									headers: { type: "array", items: { type: "string" } },
									richHeaders: { type: "array", items: FLOW_RUNS_SCHEMA, description: "可选表头富文本单元格数组（优先于headers）" },
									rows: { type: "array", items: { type: "array", items: { type: "string" } } },
									richRows: { type: "array", items: { type: "array", items: FLOW_RUNS_SCHEMA }, description: "可选表体富文本单元格二维数组（优先于rows，支持局部加粗/标红/底纹/换行）" },
									colWidths: { type: "array", items: { type: "number" }, description: "列宽比例权重数组（长度须等于列数，按总和归一化铺满正文宽）" },
									colAligns: { type: "array", items: { type: "string", enum: ["left", "center", "right"] } },
									headerRows: { type: "integer", description: "复合表头行数（默认有headers时为1，跨页续表时重复）" },
									repeatHeader: { type: "boolean", description: "跨页续表是否重复表头，默认true" },
									autoColWidths: { type: "boolean", description: "未传colWidths时是否按单元格内容自适应分配列宽" },
									preset: { type: "string", enum: ["grid", "three-line", "zebra", "plain"] },
									headerBackground: { type: "string" },
									merges: {
										type: "array",
										description: "单元格合并（行列均从1开始）",
										items: {
											type: "object",
											properties: { row: { type: "integer" }, col: { type: "integer" }, rowSpan: { type: "integer" }, colSpan: { type: "integer" } },
										},
									},
								},
							},
							callout: {
								type: "object",
								description: "提示或引用框规范（超长内容自动跨页续排，支持半透明色与矢量渐变底纹）",
								properties: {
									title: { type: "string" },
									text: { type: "string" },
									runs: FLOW_RUNS_SCHEMA,
									borderColor: { type: "string", description: "颜色#RRGGBB或#RRGGBBAA" },
									background: { type: "string", description: "底纹#RRGGBB或#RRGGBBAA" },
									gradient: GRADIENT_SCHEMA,
									accentWidth: { type: "number" },
									padding: { type: "number" },
								},
							},
							code: {
								type: "object",
								description: "等宽底纹代码块规范（支持语言标签、渐变/半透明底纹与长代码按行跨页续排）",
								properties: {
									language: { type: "string" },
									code: { type: "string" },
									borderColor: { type: "string", description: "颜色#RRGGBB或#RRGGBBAA" },
									background: { type: "string", description: "底纹#RRGGBB或#RRGGBBAA" },
									gradient: GRADIENT_SCHEMA,
									accentWidth: { type: "number" },
									padding: { type: "number" },
								},
							},
							toc: {
								type: "object",
								description: "正文目录块规范（可置于正文最前，entries省略时自动按文档已有大纲与本批全部后序标题自动收敛真实页码，并默认附带可点击内部跳转）",
								properties: {
									title: { type: "string", description: "目录标题，如“目录”" },
									leader: { type: "string", enum: ["dots", "line", "none"], description: "引导符样式，默认dots" },
									indent: { type: "number", description: "层级缩进增量mm，默认5.5" },
									clickable: { type: "boolean", description: "是否生成可点击页内跳转链接，默认true" },
									entries: {
										type: "array",
										items: {
											type: "object",
											properties: {
												level: { type: "integer", description: "层级1-4" },
												title: { type: "string" },
												page: { type: "integer", description: "显示页码（从1开始）" },
												top: { type: "number", description: "可选目标页纵坐标mm" },
											},
											required: ["title"],
										},
									},
								},
							},
							columns: {
								type: "array",
								description: "并排多栏（2至4栏），每栏含width权重、可选卡片样式(background/borderColor/borderWidth/padding)与blocks子块数组（不可嵌套table/columns/pageBreak/sectionBreak/toc）",
								items: {
									type: "object",
									properties: {
										width: { type: "number" },
										background: { type: "string", description: "卡片底纹#RRGGBB或#RRGGBBAA" },
										gradient: GRADIENT_SCHEMA,
										borderColor: { type: "string", description: "卡片边框色#RRGGBB或#RRGGBBAA" },
										borderWidth: { type: "number", description: "卡片边框线宽mm" },
										padding: { type: "number", description: "卡片内边距mm" },
										blocks: { type: "array", items: { type: "object" } },
									},
								},
							},
							columnGap: { type: "number", description: "多栏间距mm" },
						},
						required: ["type"],
					},
				},
			},
			required: ["blocks"],
		},
		async run(ctx, args) {
			if (!ctx.getState().doc) await ctx.createBlankDocument("", 210, 297);
			await ctx.ensureEditing();
			const baseFont = await ctx.resolveFont(args.font || "");
			if (!nativeHost && !baseFont.fontID && !baseFont.bytes) throw missingFontError();
			const extraImages = [];
			const svgTargets = [];
			const usedNames = new Set();
			const binder = makeRichTextFontBinder(ctx, usedNames);
			const docFontRef = binder.seed(args.font || "", baseFont);
			const bindFont = async name => String(name || "").trim() ? binder.bind(name) : "";
			const nonNeg = v => { const n = Number(v); return Number.isFinite(n) && n > 0 ? n : 0; };
			const convertBlock = async rawBlk => {
				if (!rawBlk || typeof rawBlk !== "object") return null;
				const blkType = String(rawBlk.type || "");
				if (blkType === "svg" || (blkType === "image" && (rawBlk.svg || rawBlk.image?.svg))) {
					const rawSVG = String(rawBlk.svg || rawBlk.image?.svg || "");
					const widthMM = nonNeg(rawBlk.width || rawBlk.image?.width);
					const heightMM = nonNeg(rawBlk.height || rawBlk.image?.height);
					const rawAlign = String(rawBlk.align || rawBlk.image?.align || "center").toLowerCase();
					const out = {
						type: "svg",
						font: rawBlk.font ? await bindFont(rawBlk.font) : "",
						spaceBefore: nonNeg(rawBlk.spaceBefore),
						spaceAfter: nonNeg(rawBlk.spaceAfter),
						svg: {
							svg: rawSVG,
							width: widthMM || (heightMM ? 0 : 140),
							height: heightMM,
							align: SVG_ALIGN_SET.has(rawAlign) ? rawAlign : "center",
							caption: normalizeModelText(rawBlk.caption || rawBlk.image?.caption || ""),
							captionSize: rawBlk.captionSize ? ptToMM(rawBlk.captionSize) : (rawBlk.image?.captionSize ? ptToMM(rawBlk.image.captionSize) : 0),
							captionColor: rawBlk.captionColor || rawBlk.image?.captionColor || "",
						},
					};
					if (typeof rawBlk.keepWithNext === "boolean") out.keepWithNext = rawBlk.keepWithNext;
					svgTargets.push(out);
					return out;
				}
				if (blkType === "image") {
					const srcTabId = Number(rawBlk.sourceTabId ?? rawBlk.image?.sourceTabId);
					let imgKey = String(rawBlk.resourceID || rawBlk.image?.resourceID || "").trim();
					const widthMM = nonNeg(rawBlk.width || rawBlk.image?.width);
					const heightMM = nonNeg(rawBlk.height || rawBlk.image?.height);
					if (Number.isInteger(srcTabId) && srcTabId >= 1) {
						const srcObjId = String(rawBlk.objectID || rawBlk.image?.objectID || "").trim();
						const srcPage = Number(rawBlk.sourcePage ?? rawBlk.image?.sourcePage) || 1;
						const pulled = await extractCrossTabImageBytes(ctx, srcTabId, { page: srcPage, objectID: srcObjId, resourceID: imgKey });
						imgKey = `__ai_img_${extraImages.length + 1}`;
						extraImages.push({ key: imgKey, data: pulled.bytes });
					} else if (!imgKey) {
						const ref = String(rawBlk.imageRef || rawBlk.image?.imageRef || "").trim();
						const att = ctx.getAttachment(ref);
						if (!att) throw new Error(ref ? `未找到贴图：${ref}` : "请提供imageRef贴图、resourceID文档图片资源或sourceTabId跨标签图片");
						imgKey = `__ai_img_${extraImages.length + 1}`;
						extraImages.push({ key: imgKey, data: att.bytes });
					}
					const rawAlign = String(rawBlk.align || rawBlk.image?.align || "center").toLowerCase();
					const out = {
						type: "image",
						font: rawBlk.font ? await bindFont(rawBlk.font) : "",
						spaceBefore: nonNeg(rawBlk.spaceBefore),
						spaceAfter: nonNeg(rawBlk.spaceAfter),
						image: {
							resourceID: imgKey,
							width: widthMM,
							height: heightMM,
							align: SVG_ALIGN_SET.has(rawAlign) ? rawAlign : "center",
							caption: normalizeModelText(rawBlk.caption || rawBlk.image?.caption || ""),
							captionSize: rawBlk.captionSize ? ptToMM(rawBlk.captionSize) : (rawBlk.image?.captionSize ? ptToMM(rawBlk.image.captionSize) : 0),
							captionColor: rawBlk.captionColor || rawBlk.image?.captionColor || "",
						},
					};
					if (typeof rawBlk.keepWithNext === "boolean") out.keepWithNext = rawBlk.keepWithNext;
					return out;
				}
				const blk = { type: blkType };
				if (rawBlk.text !== undefined) blk.text = normalizeModelText(String(rawBlk.text));
				if (Array.isArray(rawBlk.runs) && rawBlk.runs.length) blk.runs = await normalizeFlowRunsInput(rawBlk.runs, bindFont);
				if (Array.isArray(rawBlk.items)) blk.items = rawBlk.items.map(it => normalizeModelText(String(it ?? "")));
				if (Array.isArray(rawBlk.richItems) && rawBlk.richItems.length) {
					blk.richItems = [];
					for (const itemRuns of rawBlk.richItems) {
						blk.richItems.push(await normalizeFlowRunsInput(itemRuns, bindFont));
					}
				}
				if (Array.isArray(rawBlk.nodes) && rawBlk.nodes.length) {
					blk.nodes = await normalizeFlowListNodes(rawBlk.nodes, bindFont);
				}
				if (typeof rawBlk.ordered === "boolean") blk.ordered = rawBlk.ordered;
				if (rawBlk.listStyle) blk.listStyle = String(rawBlk.listStyle);
				if (Number(rawBlk.listStart) > 0) blk.listStart = Math.trunc(Number(rawBlk.listStart));
				if (Number(rawBlk.level) > 0) blk.level = Math.trunc(Number(rawBlk.level));
				if (rawBlk.font) blk.font = await bindFont(rawBlk.font);
				if (nonNeg(rawBlk.fontSize)) blk.fontSize = ptToMM(rawBlk.fontSize);
				if (typeof rawBlk.bold === "boolean") blk.bold = rawBlk.bold;
				if (typeof rawBlk.italic === "boolean") blk.italic = rawBlk.italic;
				if (typeof rawBlk.underline === "boolean") blk.underline = rawBlk.underline;
				if (typeof rawBlk.strikeout === "boolean") blk.strikeout = rawBlk.strikeout;
				if (rawBlk.color) blk.color = String(rawBlk.color);
				if (rawBlk.align) blk.align = String(rawBlk.align);
				if (nonNeg(rawBlk.indent)) blk.indent = nonNeg(rawBlk.indent);
				if (nonNeg(rawBlk.lineHeight)) blk.lineHeight = ptToMM(rawBlk.lineHeight);
				if (nonNeg(rawBlk.spaceBefore)) blk.spaceBefore = nonNeg(rawBlk.spaceBefore);
				if (nonNeg(rawBlk.spaceAfter)) blk.spaceAfter = nonNeg(rawBlk.spaceAfter);
				if (typeof rawBlk.keepWithNext === "boolean") blk.keepWithNext = rawBlk.keepWithNext;
				if (nonNeg(rawBlk.lineWidth)) blk.lineWidth = nonNeg(rawBlk.lineWidth);
				if (nonNeg(rawBlk.height)) blk.height = nonNeg(rawBlk.height);
				if (blkType === "sectionBreak") {
					const sSrc = rawBlk.section && typeof rawBlk.section === "object" ? rawBlk.section : rawBlk;
					const sec = {};
					if (nonNeg(sSrc.pageWidth)) sec.pageWidth = nonNeg(sSrc.pageWidth);
					if (nonNeg(sSrc.pageHeight)) sec.pageHeight = nonNeg(sSrc.pageHeight);
					if (nonNeg(sSrc.marginTop)) sec.marginTop = nonNeg(sSrc.marginTop);
					if (nonNeg(sSrc.marginBottom)) sec.marginBottom = nonNeg(sSrc.marginBottom);
					if (nonNeg(sSrc.marginLeft)) sec.marginLeft = nonNeg(sSrc.marginLeft);
					if (nonNeg(sSrc.marginRight)) sec.marginRight = nonNeg(sSrc.marginRight);
					if (sSrc.headerFooter && typeof sSrc.headerFooter === "object") {
						const secHFFont = sSrc.headerFooter.font ? await bindFont(sSrc.headerFooter.font) : "";
						const builtSecHF = buildHeaderFooterRuleSpec(sSrc.headerFooter, secHFFont, secHFFont);
						if (builtSecHF) sec.headerFooter = builtSecHF;
					}
					if (Object.keys(sec).length) blk.section = sec;
				}
				if (blkType === "table") {
					const src = rawBlk.table && typeof rawBlk.table === "object" ? rawBlk.table : rawBlk;
					const headers = Array.isArray(src.headers) ? src.headers : (Array.isArray(src.columns) ? src.columns : []);
					const rows = Array.isArray(src.rows) ? src.rows.map(r => Array.isArray(r) ? r.map(c => normalizeModelText(String(c ?? ""))) : []) : [];
					const richHeaders = [];
					if (Array.isArray(src.richHeaders) && src.richHeaders.length) {
						for (const cellRuns of src.richHeaders) {
							richHeaders.push(await normalizeFlowRunsInput(cellRuns, bindFont));
						}
					}
					const richRows = [];
					if (Array.isArray(src.richRows) && src.richRows.length) {
						for (const rowCells of src.richRows) {
							const convertedRow = [];
							for (const cellRuns of Array.isArray(rowCells) ? rowCells : []) {
								convertedRow.push(await normalizeFlowRunsInput(cellRuns, bindFont));
							}
							richRows.push(convertedRow);
						}
					}
					const merges = Array.isArray(src.merges) ? src.merges.map(m => ({
						row: Math.max(0, (Number(m.row) || 1) - 1),
						col: Math.max(0, (Number(m.col) || 1) - 1),
						rowSpan: Math.max(1, Number(m.rowSpan) || 1),
						colSpan: Math.max(1, Number(m.colSpan) || 1),
					})) : [];
					blk.table = {
						headers: headers.map(h => normalizeModelText(String(h ?? ""))),
						rows,
						colWidths: Array.isArray(src.colWidths) ? src.colWidths.map(Number) : [],
						colAligns: Array.isArray(src.colAligns) ? src.colAligns.map(String) : [],
						preset: src.preset ? String(src.preset) : "",
						headerBackground: src.headerBackground || src.headerBg || "",
						merges,
					};
					if (Number(src.headerRows) > 0) blk.table.headerRows = Math.trunc(Number(src.headerRows));
					if (typeof src.repeatHeader === "boolean") blk.table.repeatHeader = src.repeatHeader;
					if (typeof src.autoColWidths === "boolean") blk.table.autoColWidths = src.autoColWidths;
					if (richHeaders.length) blk.table.richHeaders = richHeaders;
					if (richRows.length) blk.table.richRows = richRows;
				}
				if (blkType === "callout") {
					const cSrc = rawBlk.callout && typeof rawBlk.callout === "object" ? rawBlk.callout : rawBlk;
					const callout = {
						title: normalizeModelText(String(cSrc.title || "")),
						text: normalizeModelText(String(cSrc.text || "")),
						borderColor: String(cSrc.borderColor || ""),
						background: String(cSrc.background || ""),
						accentWidth: nonNeg(cSrc.accentWidth),
						padding: nonNeg(cSrc.padding),
					};
					const grad = normalizeGradientInput(cSrc.gradient);
					if (grad) callout.gradient = grad;
					if (Array.isArray(cSrc.runs) && cSrc.runs.length) callout.runs = await normalizeFlowRunsInput(cSrc.runs, bindFont);
					blk.callout = callout;
				}
				if (blkType === "code") {
					const cSrc = rawBlk.code && typeof rawBlk.code === "object" ? rawBlk.code : rawBlk;
					blk.code = {
						language: String(cSrc.language || ""),
						code: String(typeof cSrc.code === "string" ? cSrc.code : (rawBlk.text || "")),
						borderColor: String(cSrc.borderColor || ""),
						background: String(cSrc.background || ""),
						accentWidth: nonNeg(cSrc.accentWidth),
						padding: nonNeg(cSrc.padding),
					};
					const grad = normalizeGradientInput(cSrc.gradient);
					if (grad) blk.code.gradient = grad;
				}
				if (blkType === "toc") {
					const tSrc = rawBlk.toc && typeof rawBlk.toc === "object" ? rawBlk.toc : rawBlk;
					const entries = Array.isArray(tSrc.entries) ? tSrc.entries.map(e => ({
						level: Number(e?.level) > 0 ? Math.trunc(Number(e.level)) : 1,
						title: normalizeModelText(String(e?.title || "")),
						page: Number(e?.page) > 0 ? Math.trunc(Number(e.page)) : 0,
						...(Number(e?.top) > 0 ? { top: Number(e.top) } : {}),
					})).filter(e => e.title.trim()) : [];
					blk.toc = {
						title: normalizeModelText(String(tSrc.title || "")),
						leader: String(tSrc.leader || ""),
						indent: nonNeg(tSrc.indent),
						entries,
					};
					if (typeof tSrc.clickable === "boolean") blk.toc.clickable = tSrc.clickable;
				}
				if (blkType === "columns" && Array.isArray(rawBlk.columns)) {
					blk.columnGap = nonNeg(rawBlk.columnGap);
					blk.columns = [];
					for (const col of rawBlk.columns) {
						const colBlocks = [];
						for (const child of Array.isArray(col?.blocks) ? col.blocks : []) {
							const converted = await convertBlock(child);
							if (converted) colBlocks.push(converted);
						}
						const colSpec = { width: nonNeg(col?.width), blocks: colBlocks };
						if (col?.background) colSpec.background = String(col.background);
						const colGrad = normalizeGradientInput(col?.gradient);
						if (colGrad) colSpec.gradient = colGrad;
						if (col?.borderColor) colSpec.borderColor = String(col.borderColor);
						if (nonNeg(col?.borderWidth)) colSpec.borderWidth = nonNeg(col.borderWidth);
						if (nonNeg(col?.padding)) colSpec.padding = nonNeg(col.padding);
						blk.columns.push(colSpec);
					}
				}
				return blk;
			};
			const blocks = [];
			for (const rawBlk of Array.isArray(args.blocks) ? args.blocks : []) {
				const converted = await convertBlock(rawBlk);
				if (converted) blocks.push(converted);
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
				autoOutline: Boolean(args.autoOutline),
				blocks,
			};
			if (args.headerFooter && typeof args.headerFooter === "object") {
				const hfFont = args.headerFooter.font ? await bindFont(args.headerFooter.font) : "";
				const built = buildHeaderFooterRuleSpec(args.headerFooter, hfFont, hfFont);
				if (built) spec.headerFooter = built;
			}
			const startPage = Number(args.startPage) > 0 ? Number(args.startPage) - 1 : -1;
			const startY = Number(args.startY) > 0 ? Number(args.startY) : 0;
			ctx.getState().lastFlowResult = null;
			const commitFlow = async () => {
				const extraFontPayload = binder.payload();
				const extraImagePayload = extraImages.length ? extraImages.map(({ key, data }) => ({ key, data })) : null;
				return commitWithFontRecovery(
					ctx,
					"ofdgoAppendFlowContent",
					[startPage, startY, JSON.stringify(spec), docFontRef ? null : baseFont.bytes, extraFontPayload, extraImagePayload],
					4,
					""
				);
			};
			let ok = false;
			try {
				ok = await commitFlow();
			} catch (err) {
				if (err?.code === "unsupportedSVG" && svgTargets.length) {
					for (const target of svgTargets) {
						const rawSVG = target.svg?.svg || "";
						const rendered = await renderSVGToPNG(rawSVG, target.svg?.width || (target.svg?.height ? 0 : 140), target.svg?.height || 0, baseFont.name);
						const imgKey = `__ai_img_${extraImages.length + 1}`;
						extraImages.push({ key: imgKey, data: rendered.bytes });
						target.type = "image";
						target.image = {
							resourceID: imgKey,
							width: rendered.widthMM,
							height: rendered.heightMM,
							align: target.svg?.align || "center",
							caption: target.svg?.caption || "",
							captionSize: target.svg?.captionSize || 0,
							captionColor: target.svg?.captionColor || "",
						};
						delete target.svg;
					}
					ok = await commitFlow();
				} else {
					throw err;
				}
			}
			if (!ok) throw new Error("排版写入失败");
			const addedFonts = ctx.getState().lastAddedFonts;
			if (addedFonts && typeof addedFonts === "object" && ctx.rememberEmbeddedFont) {
				if (addedFonts.__base__ && baseFont.choiceKey) {
					ctx.rememberEmbeddedFont(baseFont.choiceKey, addedFonts.__base__, baseFont.name);
				}
				for (const entry of binder.entries()) {
					const fid = addedFonts[entry.key];
					if (fid && entry.choiceKey) ctx.rememberEmbeddedFont(entry.choiceKey, fid, entry.name);
				}
			}
			if (spec.headerFooter) {
				const curState = ctx.getState();
				const existingRules = Array.isArray(curState.lastHeaderFooterResult?.rules) ? curState.lastHeaderFooterResult.rules : [];
				curState.lastHeaderFooterResult = { rules: existingRules.length ? existingRules : [spec.headerFooter], managedObjects: curState.lastHeaderFooterResult?.managedObjects || {} };
			}
			const flow = ctx.getState().lastFlowResult || { startPage: 0, endPage: ctx.getState().pageIndex, addedPages: 0, objectIDs: [], headings: [] };
			await ctx.navigatePage(flow.endPage);
			const headings = Array.isArray(flow.headings) ? flow.headings.map(h => ({ level: h.level, title: h.title, page: h.page + 1, ...(h.y ? { y: roundMM(h.y) } : {}) })) : [];
			return {
				detail: `共${spec.blocks.length}项`,
				result: {
					startPage: flow.startPage + 1,
					endPage: flow.endPage + 1,
					addedPages: flow.addedPages,
					objects: flow.objectIDs?.length || 0,
					objectIDs: flow.objectIDs || [],
					headings,
					cursorY: roundMM(flow.cursorY),
					fonts: [...usedNames],
				},
			};
		},
	},
	{
		name: "insert_text",
		label: () => "插入文字",
		description: "在指定页精确毫米坐标插入可编辑富文本框（支持单段文本或段内runs混排、字体/字号/颜色/粗斜/对齐/行距），适合封面、角标、落款或局部补字。",
		parameters: {
			type: "object",
			properties: {
				page: { type: "integer", description: "页码，默认当前页" },
				x: { type: "number", description: "左上角X坐标mm" },
				y: { type: "number", description: "左上角Y坐标mm" },
				width: { type: "number", description: "文本框宽度mm（默认80）" },
				text: { type: "string", description: "纯文本内容（text与runs至少提供其一）" },
				runs: RICH_RUNS_SCHEMA,
				font: { type: "string" },
				fontSize: { type: "number", description: "字号pt，默认12" },
				color: { type: "string", description: "颜色#RRGGBB或#RRGGBBAA" },
				bold: { type: "boolean" },
				italic: { type: "boolean" },
				underline: { type: "boolean" },
				strikeout: { type: "boolean" },
				align: { type: "string", enum: ["left", "center", "right", "justify"] },
				lineHeight: { type: "number", description: "行距pt，0或省略为自动行距" },
			},
			required: ["x", "y"],
		},
		async run(ctx, args) {
			await ctx.ensureEditing();
			const st = ctx.getState();
			const pageIdx = clampPage(args.page, st.doc?.pageCount, st.pageIndex + 1) - 1;
			const binder = makeRichTextFontBinder(ctx);
			const baseFontRef = await binder.bind(args.font || "");
			if (!nativeHost && !baseFontRef) throw missingFontError();
			const baseSize = ptToMM(args.fontSize || 12);
			const baseFmt = {
				font: baseFontRef,
				size: baseSize,
				color: String(args.color || "#000000"),
				bold: Boolean(args.bold),
				italic: Boolean(args.italic),
				underline: Boolean(args.underline),
				strikeout: Boolean(args.strikeout),
				shadow: false,
				background: "",
			};
			let runs = [];
			if (Array.isArray(args.runs) && args.runs.length) {
				runs = await buildRichRuns(args.runs, baseFmt, binder);
			} else {
				const txt = normalizeModelText(String(args.text ?? ""));
				if (!txt) throw new Error("缺少文字内容");
				runs.push({ text: txt, format: baseFmt });
			}
			if (!runs.length) throw new Error("缺少文字内容");
			const rt = {
				autoWidth: false,
				runs,
				layout: {
					autoBidi: true,
					wrap: true,
					align: String(args.align || "left"),
					lineHeight: args.lineHeight ? ptToMM(args.lineHeight) : 0,
				},
			};
			const box = { x: finiteCoord(args.x, 20), y: finiteCoord(args.y, 20), width: Math.max(10, Number(args.width) || 80), height: 10 };
			const checkText = runs.map(r => r.text || "").join("");
			const ok = await commitWithFontRecovery(ctx, "ofdgoSaveRichText", [pageIdx, "", JSON.stringify(rt), box, binder.payload()], 4, checkText, { index: pageIdx });
			if (!ok) throw new Error("插入文字失败");
			const createdID = ctx.getState().lastChangedIDs?.[0] || "";
			await ctx.navigatePage(pageIdx);
			return { detail: `第${pageIdx + 1}页`, result: await describeCreatedObject(ctx, pageIdx, { x: roundMM(box.x), y: roundMM(box.y), width: roundMM(box.width) }, createdID) };
		},
	},
	{
		name: "insert_svg",
		label: () => "插入矢量",
		description: "将标准SVG图表、流程图、架构图或装饰矢量图优先直接编译为OFD原生矢量复合对象插入指定页毫米坐标（支持无损缩放与文字检索，含滤镜/遮罩等超集特性时自动退回300DPI高清图片兜底），返回新建objectID与外接框。",
		parameters: {
			type: "object",
			properties: {
				page: { type: "integer", description: "页码，默认当前页" },
				svg: { type: "string", description: "完整<svg>...</svg>源码：需含viewBox，仅用标准图形/path/text/渐变/clipPath/marker，禁用script/foreignObject/外链图，文字留足边距防裁边" },
				x: { type: "number", description: "左上角X坐标mm（支持0）" },
				y: { type: "number", description: "左上角Y坐标mm（支持0）" },
				width: { type: "number", description: "目标宽度mm（默认120）" },
				height: { type: "number", description: "可选目标高度mm，留空按viewBox比例自动计算" },
				font: { type: "string", description: "可选SVG内文字使用的字体名" },
			},
			required: ["svg", "x", "y"],
		},
		async run(ctx, args) {
			if (!ctx.getState().doc) await ctx.createBlankDocument("", 210, 297);
			await ctx.ensureEditing();
			const st = ctx.getState();
			const pageIdx = clampPage(args.page, st.doc?.pageCount, st.pageIndex + 1) - 1;
			const rawW = Number(args.width) || 0;
			const rawH = Number(args.height) || 0;
			const wMM = rawW || (rawH ? 0 : 120);
			const hMM = rawH;
			const x = finiteCoord(args.x, 20);
			const y = finiteCoord(args.y, 20);
			const font = await ctx.resolveFont(args.font || "");
			let vector = true;
			let fallbackW = wMM;
			let fallbackH = hMM;
			try {
				const ok = await ctx.changeDocument("ofdgoInsertSVG", pageIdx, String(args.svg || ""), x, y, wMM, hMM, font.fontID || "", font.bytes || null);
				if (!ok) throw new Error("插入矢量失败");
			} catch (err) {
				if (err?.code === "unsupportedSVG") {
					vector = false;
					const rendered = await renderSVGToPNG(args.svg, wMM, hMM, font.name || "");
					fallbackW = rendered.widthMM;
					fallbackH = rendered.heightMM;
					const ok = await ctx.changeDocument("ofdgoInsertImage", pageIdx, rendered.bytes, x, y, rendered.widthMM);
					if (!ok) throw new Error("插入配图失败");
				} else {
					throw err;
				}
			}
			const createdID = ctx.getState().lastChangedIDs?.[0] || "";
			await ctx.navigatePage(pageIdx);
			return {
				detail: `第${pageIdx + 1}页`,
				result: await describeCreatedObject(ctx, pageIdx, { vector, x: roundMM(x), y: roundMM(y), width: roundMM(fallbackW), ...(fallbackH ? { height: roundMM(fallbackH) } : {}) }, createdID),
			};
		},
	},
	{
		name: "insert_image",
		label: () => "插入图片",
		description: "将用户贴图(imageRef)、当前文档已有图片资源(resourceID)或其他已开标签的图片(sourceTabId+resourceID/objectID)按原始比例高清插入指定页毫米坐标，返回新建objectID与外接框。",
		parameters: {
			type: "object",
			properties: {
				page: { type: "integer", description: "页码，默认当前页" },
				imageRef: { type: "string", description: "用户贴图引用标识（如img_1），与resourceID/sourceTabId互斥" },
				resourceID: { type: "string", description: "图片资源ID（可从get_document_info或list_page_objects获得）；配合sourceTabId时可跨标签借图" },
				sourceTabId: { type: "integer", description: "可选来源标签ID，用于从其他已开标签高清借图插入当前页" },
				sourcePage: { type: "integer", description: "配合sourceTabId+objectID时指定的来源页码（1基），默认1" },
				objectID: { type: "string", description: "配合sourceTabId时可选的来源图片/模板图/签章对象ID" },
				x: { type: "number", description: "左上角X坐标mm（支持0）" },
				y: { type: "number", description: "左上角Y坐标mm（支持0）" },
				width: { type: "number", description: "目标宽度mm，默认80" },
			},
			required: ["x", "y"],
		},
		async run(ctx, args) {
			const hasSrcTab = args.sourceTabId !== undefined && args.sourceTabId !== null && String(args.sourceTabId).trim() !== "";
			const srcTabId = hasSrcTab ? Number(args.sourceTabId) : NaN;
			if (hasSrcTab && (!Number.isInteger(srcTabId) || srcTabId < 1)) throw new Error(`无效的来源标签ID：${args.sourceTabId}`);
			const reuseID = String(args.resourceID || "").trim();
			const srcObjId = String(args.objectID || "").trim();
			const ref = String(args.imageRef || "").trim();
			const rawW = Number(args.width);
			const wMM = Number.isFinite(rawW) && rawW > 0 ? rawW : 80;
			const x = finiteCoord(args.x, 20);
			const y = finiteCoord(args.y, 20);
			if (hasSrcTab) {
				const pulled = await extractCrossTabImageBytes(ctx, srcTabId, { page: args.sourcePage, objectID: srcObjId, resourceID: reuseID });
				if (!ctx.getState().doc) await ctx.createBlankDocument("", 210, 297);
				await ctx.ensureEditing();
				const st = ctx.getState();
				const pageIdx = clampPage(args.page, st.doc?.pageCount, st.pageIndex + 1) - 1;
				const ok = await ctx.changeDocument("ofdgoInsertImage", pageIdx, pulled.bytes, x, y, wMM);
				if (!ok) throw new Error("插入图片失败");
				const createdID = ctx.getState().lastChangedIDs?.[0] || "";
				await ctx.navigatePage(pageIdx);
				return {
					detail: `标签${srcTabId}、第${pageIdx + 1}页`,
					result: await describeCreatedObject(ctx, pageIdx, { sourceTabId: srcTabId, ...(pulled.resourceID ? { resourceID: pulled.resourceID } : {}), x: roundMM(x), y: roundMM(y), width: roundMM(wMM) }, createdID),
				};
			}
			if (!reuseID && !ref) throw new Error("请提供imageRef贴图、resourceID文档图片资源或sourceTabId跨标签图片");
			const att = !reuseID ? ctx.getAttachment(ref) : null;
			if (!reuseID && !att) throw new Error(`未找到贴图：${ref}`);
			if (!ctx.getState().doc) await ctx.createBlankDocument("", 210, 297);
			await ctx.ensureEditing();
			const st = ctx.getState();
			const pageIdx = clampPage(args.page, st.doc?.pageCount, st.pageIndex + 1) - 1;
			if (reuseID) {
				const ok = await ctx.changeDocument("ofdgoInsertImage", pageIdx, reuseID, x, y, wMM);
				if (!ok) throw new Error("插入图片失败");
				const createdID = ctx.getState().lastChangedIDs?.[0] || "";
				await ctx.navigatePage(pageIdx);
				return { detail: `第${pageIdx + 1}页`, result: await describeCreatedObject(ctx, pageIdx, { resourceID: reuseID, x: roundMM(x), y: roundMM(y), width: roundMM(wMM) }, createdID) };
			}
			const hMM = att.width > 0 ? wMM * att.height / att.width : wMM;
			const ok = await ctx.changeDocument("ofdgoInsertImage", pageIdx, att.bytes, x, y, wMM);
			if (!ok) throw new Error("插入图片失败");
			const createdID = ctx.getState().lastChangedIDs?.[0] || "";
			await ctx.navigatePage(pageIdx);
			return { detail: `第${pageIdx + 1}页`, result: await describeCreatedObject(ctx, pageIdx, { imageRef: att.ref, x: roundMM(x), y: roundMM(y), width: roundMM(wMM), height: roundMM(hMM) }, createdID) };
		},
	},
	{
		name: "manage_table",
		label: a => ({ read: "读取表格", update_cells: "修改表格", style_cells: "美化表格", preset: "美化表格" }[a?.action] || "编辑表格"),
		description: "原地读取或修改已有表格（含正文表格与template:<id>/<idx>模板表格；新建表格请用append_flow_content的table块）：支持read读全表、update_cells批量改格、style_cells改底纹/边框/文字样式、insert_row/delete_rows/insert_col/delete_cols、merge/split合并拆分、resize_col/resize_row/distribute_cols/distribute_rows与preset风格。行列均从1开始且第1行包含表头。",
		parameters: {
			type: "object",
			properties: {
				page: { type: "integer", description: "页码，默认当前页" },
				id: { type: "string", description: "表格对象ID（含template:<id>/<idx>，省略时自动选取该页第一个表格）" },
				action: {
					type: "string",
					enum: ["read", "update_cells", "style_cells", "insert_row", "delete_rows", "insert_col", "delete_cols", "merge", "split", "resize_col", "resize_row", "distribute_cols", "distribute_rows", "preset", "clear_cells"],
				},
				row: { type: "integer", description: "行号（1基；insert_row时为前插位置，省略则末尾追加）" },
				col: { type: "integer", description: "列号（1基；insert_col时为前插位置，省略则末尾追加）" },
				startRow: { type: "integer", description: "起始行号（1基）" },
				startCol: { type: "integer", description: "起始列号（1基）" },
				endRow: { type: "integer", description: "结束行号（1基）" },
				endCol: { type: "integer", description: "结束列号（1基）" },
				cells: {
					type: "array",
					description: "update_cells逐格修改列表",
					items: {
						type: "object",
						properties: { row: { type: "integer" }, col: { type: "integer" }, text: { type: "string" } },
						required: ["row", "col", "text"],
					},
				},
				grid: { type: "array", items: { type: "array", items: { type: "string" } }, description: "update_cells二维批量填入（配合startRow/startCol）" },
				width: { type: "number", description: "列宽mm" },
				height: { type: "number", description: "行高mm" },
				keepTotalWidth: { type: "boolean", description: "resize_col时是否保持表格总宽不变" },
				preset: { type: "string", enum: ["grid", "three-line", "zebra", "plain"] },
				header: { type: "boolean", description: "preset是否将首行作为表头，默认true" },
				background: { type: "string", description: "单元格底纹#RRGGBB或#RRGGBBAA" },
				valign: { type: "string", enum: ["top", "middle", "bottom"] },
				borderScope: { type: "string", enum: ["all", "outer", "inner", "top", "bottom", "left", "right", "none", "three-line"] },
				borderStyle: { type: "string", enum: ["none", "solid", "dashed", "dotted"] },
				borderWidth: { type: "number", description: "边框线宽mm" },
				borderColor: { type: "string", description: "边框颜色#RRGGBB或#RRGGBBAA" },
				font: { type: "string" },
				fontSize: { type: "number", description: "字号pt" },
				color: { type: "string" },
				bold: { type: "boolean" },
				italic: { type: "boolean" },
				underline: { type: "boolean" },
				strikeout: { type: "boolean" },
				align: { type: "string", enum: ["left", "center", "right", "justify"] },
				lineHeight: { type: "number", description: "行距pt，传0恢复自动行距" },
			},
			required: ["action"],
		},
		async run(ctx, args) {
			const action = String(args.action || "");
			const isReadAction = action === "read";
			if (!isReadAction) await ctx.ensureEditing();
			else ctx.requireDoc();
			const st = ctx.getState();
			const totalPages = st.doc?.pageCount || 1;
			let pageIdx = clampPage(args.page, totalPages, st.pageIndex + 1) - 1;
			const wantedID = args.id ? String(args.id).trim() : "";
			const findTableOnPage = async pIdx => {
				if (wantedID) {
					const det = await ctx.callWASM("ofdgoObjectDetail", pIdx, [wantedID]).catch(() => null);
					const hit = (det?.objects || []).find(o => o?.id === wantedID && (o?.table || o?.type === "TableObject"));
					if (hit) return hit;
				}
				const listed = await ctx.callWASM("ofdgoListPageObjects", pIdx, { lite: true, kind: "table", offset: 0, limit: 50 });
				const candidates = Array.isArray(listed?.objects) ? listed.objects : [];
				const picked = wantedID ? candidates.find(o => o?.id === wantedID) : candidates[0];
				if (!picked) return null;
				if (Array.isArray(picked.table?.cells)) return picked;
				const det = await ctx.callWASM("ofdgoObjectDetail", pIdx, [picked.id]).catch(() => null);
				return (det?.objects || []).find(o => o?.id === picked.id) || picked;
			};
			let target = await findTableOnPage(pageIdx);
			if (!target && !args.page) {
				const maxScan = Math.min(totalPages, 8);
				for (let p = 0; p < maxScan; p++) {
					if (p === pageIdx) continue;
					const hit = await findTableOnPage(p);
					if (hit) {
						target = hit;
						pageIdx = p;
						break;
					}
				}
			}
			if (!target) throw new Error(wantedID ? "未找到指定表格" : "当前文档没有可编辑表格");
			const id = target.id;
			const tbl = target.table;
			if (isReadAction) {
				if (!st.editing && !Array.isArray(tbl?.cells)) {
					const pageTextRaw = await ctx.callWASM("ofdgoPageText", pageIdx).catch(() => null);
					const { rows: rowCount, cols: colCount, matrix, merges } = extractReadOnlyTableMatrix(target, pageTextRaw);
					return {
						detail: `${rowCount}行${colCount}列`,
						result: {
							page: pageIdx + 1,
							id,
							readOnly: true,
							...(target.template || String(id).startsWith("template:") ? { inTemplate: true } : {}),
							rows: rowCount,
							cols: colCount,
							x: roundMM(target.x),
							y: roundMM(target.y),
							width: roundMM(target.width),
							height: roundMM(target.height),
							cells: matrix,
							merges,
						},
					};
				}
				const { rows: rowCount, cols: colCount, matrix, merges } = buildTableMatrix(tbl);
				return {
					detail: `${rowCount}行${colCount}列`,
					result: { page: pageIdx + 1, id, ...(target.template || String(id).startsWith("template:") ? { inTemplate: true } : {}), rows: rowCount, cols: colCount, colWidths: (tbl.colWidths || []).map(w => roundMM(w)), cells: matrix, merges },
				};
			}
			const { rows: rowCount, cols: colCount } = buildTableMatrix(tbl);
			const makeRange = () => ({
				startRow: Math.max(0, (Number(args.startRow || args.row) || 1) - 1),
				startCol: Math.max(0, (Number(args.startCol || args.col) || 1) - 1),
				endRow: Math.max(0, (Number(args.endRow || args.row) || rowCount) - 1),
				endCol: Math.max(0, (Number(args.endCol || args.col) || colCount) - 1),
			});
			if (action === "update_cells") {
				if (Array.isArray(args.grid) && args.grid.length) {
					const startRow = Math.max(0, (Number(args.startRow || args.row) || 1) - 1);
					const startCol = Math.max(0, (Number(args.startCol || args.col) || 1) - 1);
					const grid = args.grid.map(r => Array.isArray(r) ? r.map(c => normalizeModelText(String(c ?? ""))) : []);
					const cellCount = grid.reduce((sum, r) => sum + r.length, 0);
					const ok = await ctx.changeDocument("ofdgoTableAction", pageIdx, id, "pasteCells", JSON.stringify({ startRow, startCol, grid }));
					if (!ok) throw new Error("更新表格失败");
					await ctx.navigatePage(pageIdx);
					return { detail: `共${cellCount}格`, result: { ok: true, page: pageIdx + 1, id, updatedRows: grid.length } };
				}
				const cells = Array.isArray(args.cells) ? args.cells : [];
				if (!cells.length) throw new Error("缺少cells或grid参数");
				const parsedCells = cells.map(entry => {
					const rowNum = Number(entry?.row);
					const colNum = Number(entry?.col);
					if (!Number.isInteger(rowNum) || rowNum < 1 || rowNum > rowCount) throw new Error(`表格行号越界或无效：${entry?.row}`);
					if (!Number.isInteger(colNum) || colNum < 1 || colNum > colCount) throw new Error(`表格列号越界或无效：${entry?.col}`);
					return {
						r: rowNum - 1,
						c: colNum - 1,
						t: normalizeModelText(String(entry.text ?? "")),
					};
				});
				const cellMap = new Map();
				let minR = Infinity, maxR = -1, minC = Infinity, maxC = -1;
				for (const item of parsedCells) {
					cellMap.set(`${item.r},${item.c}`, item.t);
					if (item.r < minR) minR = item.r;
					if (item.r > maxR) maxR = item.r;
					if (item.c < minC) minC = item.c;
					if (item.c > maxC) maxC = item.c;
				}
				const rectRows = maxR - minR + 1;
				const rectCols = maxC - minC + 1;
				if (cellMap.size === rectRows * rectCols && maxR < rowCount && maxC < colCount) {
					const grid = Array.from({ length: rectRows }, (_, dr) => Array.from({ length: rectCols }, (_, dc) => cellMap.get(`${minR + dr},${minC + dc}`) ?? ""));
					const ok = await ctx.changeDocument("ofdgoTableAction", pageIdx, id, "pasteCells", JSON.stringify({ startRow: minR, startCol: minC, grid }));
					if (!ok) throw new Error("更新表格失败");
				} else {
					const updates = parsedCells.map(item => ({ row: item.r, col: item.c, text: item.t }));
					const ok = await ctx.changeDocument("ofdgoTableAction", pageIdx, id, "updateCells", JSON.stringify({ cells: updates }));
					if (!ok) throw new Error("更新表格单元格失败");
				}
				await ctx.navigatePage(pageIdx);
				return { detail: `共${cellMap.size}格`, result: { ok: true, page: pageIdx + 1, id, updated: cellMap.size } };
			}
			if (action === "style_cells") {
				const range = makeRange();
				let changed = false;
				const stylePayload = {};
				if (args.background !== undefined) stylePayload.background = String(args.background);
				if (args.valign) stylePayload.valign = String(args.valign);
				const hasBorderProps = Boolean(args.borderStyle || args.borderWidth || args.borderColor);
				const scope = args.borderScope ? String(args.borderScope) : (hasBorderProps ? "all" : "");
				if (scope) stylePayload.borderScope = scope;
				if (args.borderStyle) stylePayload.borderStyle = String(args.borderStyle);
				else if (scope && scope !== "none") stylePayload.borderStyle = "solid";
				if (args.borderWidth) stylePayload.borderWidth = Number(args.borderWidth);
				if (args.borderColor) stylePayload.borderColor = String(args.borderColor);
				if (Object.keys(stylePayload).length) {
					const ok = await ctx.changeDocument("ofdgoStyleTableCells", pageIdx, id, JSON.stringify(range), JSON.stringify(stylePayload));
					if (!ok) throw new Error("修改表格样式失败");
					changed = true;
				}
				const fmtPayload = {};
				let fontBytes = null;
				if (args.font) {
					const f = await ctx.resolveFont(args.font);
					if (f.fontID) fmtPayload.font = f.fontID;
					else if (f.bytes) fontBytes = f.bytes;
					else throw missingFontError();
				}
				if (args.fontSize) fmtPayload.size = ptToMM(args.fontSize);
				if (args.color) fmtPayload.color = String(args.color);
				if (typeof args.bold === "boolean") fmtPayload.bold = args.bold;
				if (typeof args.italic === "boolean") fmtPayload.italic = args.italic;
				if (typeof args.underline === "boolean") fmtPayload.underline = args.underline;
				if (typeof args.strikeout === "boolean") fmtPayload.strikeout = args.strikeout;
				if (args.align) fmtPayload.align = String(args.align);
				if (args.lineHeight !== undefined) fmtPayload.lineHeight = Number(args.lineHeight) > 0 ? ptToMM(args.lineHeight) : 0;
				if (Object.keys(fmtPayload).length || fontBytes) {
					const ok = await ctx.changeDocument("ofdgoFormatTableCells", pageIdx, id, JSON.stringify(range), JSON.stringify(fmtPayload), fontBytes);
					if (!ok) throw new Error("修改表格文字格式失败");
					changed = true;
				}
				if (!changed) throw new Error("未提供样式参数");
				await ctx.navigatePage(pageIdx);
				return { detail: `第${pageIdx + 1}页`, result: { ok: true, page: pageIdx + 1, id } };
			}
			const requirePositiveInt = (val, maxVal, label) => {
				const n = Number(val);
				if (!Number.isInteger(n) || n < 1 || (maxVal && n > maxVal)) throw new Error(`${label}无效或越界：${val}`);
				return n;
			};
			let spec = null;
			if (action === "insert_row") {
				spec = ["insertRow", { row: Math.max(0, (Number(args.row) || rowCount + 1) - 1) }];
			} else if (action === "delete_rows") {
				const sr = requirePositiveInt(args.startRow ?? args.row, rowCount, "起始行号");
				const er = requirePositiveInt(args.endRow ?? sr, rowCount, "结束行号");
				spec = ["deleteRows", { startRow: sr - 1, endRow: er - 1 }];
			} else if (action === "insert_col") {
				const w = Number(args.width);
				spec = ["insertCol", { col: Math.max(0, (Number(args.col) || colCount + 1) - 1), width: Number.isFinite(w) && w > 0 ? w : 0 }];
			} else if (action === "delete_cols") {
				const sc = requirePositiveInt(args.startCol ?? args.col, colCount, "起始列号");
				const ec = requirePositiveInt(args.endCol ?? sc, colCount, "结束列号");
				spec = ["deleteCols", { startCol: sc - 1, endCol: ec - 1 }];
			} else if (action === "merge") {
				spec = ["merge", { range: makeRange() }];
			} else if (action === "split") {
				const r = requirePositiveInt(args.row ?? args.startRow, rowCount, "拆分行号");
				const c = requirePositiveInt(args.col ?? args.startCol, colCount, "拆分列号");
				spec = ["split", { row: r - 1, col: c - 1 }];
			} else if (action === "resize_col") {
				const c = requirePositiveInt(args.col, colCount, "目标列号");
				const w = Number(args.width);
				if (!Number.isFinite(w) || w <= 0) throw new Error("请提供有效的列宽width");
				spec = ["resizeCol", { col: c - 1, width: Math.max(6, w), keepTotalWidth: Boolean(args.keepTotalWidth) }];
			} else if (action === "resize_row") {
				const r = requirePositiveInt(args.row, rowCount, "目标行号");
				const h = Number(args.height);
				if (!Number.isFinite(h) || h <= 0) throw new Error("请提供有效的行高height");
				spec = ["resizeRow", { row: r - 1, height: Math.max(4, h) }];
			} else if (action === "distribute_cols") {
				spec = ["distributeCols", {}];
			} else if (action === "distribute_rows") {
				spec = ["distributeRows", {}];
			} else if (action === "preset") {
				spec = ["preset", { preset: String(args.preset || "grid"), header: args.header !== false }];
			} else if (action === "clear_cells") {
				spec = ["clearCells", { range: makeRange() }];
			}
			if (!spec) throw new Error(`不支持的表格操作：${action}`);
			const ok = await ctx.changeDocument("ofdgoTableAction", pageIdx, id, spec[0], JSON.stringify(spec[1]));
			if (!ok) throw new Error("调整表格失败");
			await ctx.navigatePage(pageIdx);
			return { detail: `第${pageIdx + 1}页`, result: { ok: true, page: pageIdx + 1, id, action } };
		},
	},
	{
		name: "insert_shape",
		label: () => "插入图形",
		description: "在指定页插入矢量图形（线条：line直线/arrow箭头/double-arrow双箭头；框体：rectangle矩形/rounded-rectangle圆角矩形/ellipse椭圆/triangle三角形/diamond菱形/hexagon六边形/star五角星/callout气泡/check勾选/cross叉选/checkbox勾框/crossbox叉框），原生支持透明度(opacity)、纯色/半透明色(#RRGGBB/#RRGGBBAA)及线性/径向渐变(fillGradient/strokeGradient)。line/arrow/double-arrow以(x,y)为起点、(w,h)为终点位移向量（水平线h=0、竖直线w=0、支持负值）；其余12种框体均为左上角坐标与宽高。",
		parameters: {
			type: "object",
			properties: {
				page: { type: "integer", description: "页码，默认当前页" },
				shape: {
					type: "string",
					enum: ["line", "arrow", "double-arrow", "rectangle", "rounded-rectangle", "ellipse", "triangle", "diamond", "hexagon", "star", "callout", "check", "cross", "checkbox", "crossbox"],
				},
				x: { type: "number", description: "起点或左上角X坐标mm（支持0）" },
				y: { type: "number", description: "起点或左上角Y坐标mm（支持0）" },
				w: { type: "number", description: "宽度或水平位移mm（竖直线传0）" },
				h: { type: "number", description: "高度或垂直位移mm（水平线传0）" },
				fill: { type: "boolean", description: "是否填充（提供fillGradient时默认true；开放图形不填充）" },
				fillColor: { type: "string", description: "填充色#RRGGBB或#RRGGBBAA" },
				fillGradient: GRADIENT_SCHEMA,
				stroke: { type: "boolean", description: "是否描边，默认true" },
				strokeColor: { type: "string", description: "描边色#RRGGBB或#RRGGBBAA" },
				strokeGradient: GRADIENT_SCHEMA,
				lineWidth: { type: "number", description: "线宽mm，默认0.5" },
				opacity: { type: "number", description: "整体不透明度0至1（默认1）" },
			},
			required: ["shape", "x", "y", "w", "h"],
		},
		async run(ctx, args) {
			if (!ctx.getState().doc) await ctx.createBlankDocument("", 210, 297);
			await ctx.ensureEditing();
			const st = ctx.getState();
			const pageIdx = clampPage(args.page, st.doc?.pageCount, st.pageIndex + 1) - 1;
			const rawShape = String(args.shape || "rectangle").trim().toLowerCase();
			const shape = rawShape === "doublearrow" ? "double-arrow" : (rawShape === "roundedrectangle" ? "rounded-rectangle" : rawShape);
			const isLine = LINE_SHAPES.has(shape);
			const isOpen = OPEN_SHAPES.has(shape);
			const x = finiteCoord(args.x, 20);
			const y = finiteCoord(args.y, 20);
			let w = finiteCoord(args.w ?? args.width, 30);
			let h = finiteCoord(args.h ?? args.height, isLine ? 0 : 15);
			if (isLine) {
				if (Math.abs(w) < 0.01 && Math.abs(h) < 0.01) w = 30;
			} else {
				w = Math.max(0.2, w);
				h = Math.max(0.2, h);
			}
			const fillGradient = isOpen ? null : normalizeGradientInput(args.fillGradient);
			const strokeGradient = normalizeGradientInput(args.strokeGradient);
			const fill = isOpen ? false : (typeof args.fill === "boolean" ? args.fill : Boolean(fillGradient));
			const stroke = args.stroke !== false;
			const extra = {};
			if (args.opacity !== undefined && args.opacity !== null && args.opacity !== "" && Number.isFinite(Number(args.opacity))) {
				extra.opacity = Math.max(0, Math.min(1, Number(args.opacity)));
			}
			if (fillGradient) extra.fillGradient = fillGradient;
			if (strokeGradient) extra.strokeGradient = strokeGradient;
			const rawLW = Number(args.lineWidth);
			const lineWidth = Number.isFinite(rawLW) && rawLW > 0 ? rawLW : 0.5;
			const shapeArgs = [
				pageIdx, shape, x, y, w, h,
				fill, args.fillColor || "#e2f0ed", stroke, args.strokeColor || "#087f6d", lineWidth,
			];
			if (Object.keys(extra).length) shapeArgs.push(JSON.stringify(extra));
			const ok = await ctx.changeDocument("ofdgoInsertShape", ...shapeArgs);
			if (!ok) throw new Error("插入图形失败");
			const createdID = ctx.getState().lastChangedIDs?.[0] || "";
			await ctx.navigatePage(pageIdx);
			return { detail: `第${pageIdx + 1}页`, result: await describeCreatedObject(ctx, pageIdx, { x: roundMM(x), y: roundMM(y), width: roundMM(Math.abs(w)), height: roundMM(Math.abs(h)) }, createdID) };
		},
	},
	{
		name: "insert_barcode",
		label: () => "插入条码",
		description: "在指定页插入纯矢量条码（qr二维码支持中文/URL、code128一维条码、ean13商品条码、pdf417国标公文二维条码），原生支持坐标/尺寸、纠错级别、一维下方明文与前景/背景色，返回新建objectID与外接框。",
		parameters: {
			type: "object",
			properties: {
				page: { type: "integer", description: "页码（1基），默认当前页" },
				kind: { type: "string", enum: ["qr", "code128", "ean13", "pdf417"], description: "条码类型，默认qr" },
				content: { type: "string", description: "条码内容（必填）" },
				x: { type: "number", description: "左上角X坐标mm（支持0）" },
				y: { type: "number", description: "左上角Y坐标mm（支持0）" },
				width: { type: "number", description: "宽度mm（可选；默认按码制规格：qr 30、code128 50、ean13 38、pdf417 64）" },
				height: { type: "number", description: "高度mm（可选；默认按码制规格：qr同width或30、code128 18、ean13 22、pdf417 20）" },
				errorLevel: { type: "string", description: "纠错级别（可选；qr为L/M/Q/H默认M，pdf417为0-8默认2）" },
				showText: { type: "boolean", description: "code128/ean13是否显示下方矢量明文，默认true" },
				foreground: { type: "string", description: "前景色#RRGGBB或#RRGGBBAA，默认#000000" },
				background: { type: "string", description: "背景色#RRGGBB/#RRGGBBAA或transparent透明底，默认#ffffff" },
			},
			required: ["kind", "content", "x", "y"],
		},
		async run(ctx, args) {
			if (!ctx.getState().doc) await ctx.createBlankDocument("", 210, 297);
			await ctx.ensureEditing();
			const st = ctx.getState();
			const pageIdx = clampPage(args.page, st.doc?.pageCount, st.pageIndex + 1) - 1;
			const opts = buildBarcodeOptions(args);
			const def = BARCODE_DEFAULTS[opts.kind];
			const x = finiteCoord(args.x, 20);
			const y = finiteCoord(args.y, 20);
			const rawW = Number(args.width);
			const rawH = Number(args.height);
			const hasW = args.width !== undefined && Number.isFinite(rawW) && rawW > 0;
			const hasH = args.height !== undefined && Number.isFinite(rawH) && rawH > 0;
			const width = Math.max(4, hasW ? rawW : (opts.kind === "qr" && hasH ? rawH : def.width));
			const height = Math.max(4, hasH ? rawH : (opts.kind === "qr" && hasW ? rawW : def.height));
			const ok = await ctx.changeDocument("ofdgoInsertBarcode", pageIdx, x, y, width, height, JSON.stringify(opts));
			if (!ok) throw new Error("插入条码失败");
			const createdID = ctx.getState().lastChangedIDs?.[0] || "";
			await ctx.navigatePage(pageIdx);
			return {
				detail: `第${pageIdx + 1}页`,
				result: await describeCreatedObject(ctx, pageIdx, { x: roundMM(x), y: roundMM(y), width: roundMM(width), height: roundMM(height), barcode: formatBarcodeInfo(opts) }, createdID),
			};
		},
	},
	{
		name: "manage_annotations",
		label: a => {
			if (a?.action === "list") return "读取批注";
			if (a?.action === "update") return "修改批注";
			if (a?.action === "delete") return ({ watermark: "删除水印", stamp: "删除印章", highlight: "删除高亮", link: "删除链接" }[a?.kind] || "删除批注");
			return a?.kind === "highlight" ? "添加高亮" : "添加批注";
		},
		description: "查询、添加、修改或删除批注、高亮与水印：list按页/类型列出全文档批注；add在指定页添加高亮或批注；update按页与ID原地修改批注说明/作者；delete按ID精确删除或按kind（如watermark/note/highlight/all）及页码范围单步原子清除。",
		parameters: {
			type: "object",
			properties: {
				action: { type: "string", enum: ["list", "add", "update", "delete"], description: "操作类型" },
				page: { type: "integer", description: "页码（1基；list时省略为全部页，add/update/delete默认当前页）" },
				pages: { type: "string", description: "delete按类型批量删除时的页码范围如1-3，留空为全部页" },
				kind: { type: "string", enum: ["all", "note", "highlight", "watermark", "stamp", "link"], description: "add支持highlight/note；list与delete可按类型筛选" },
				id: { type: "string", description: "update或单条delete时的注解ID" },
				ids: { type: "array", items: { type: "string" }, description: "delete同页多条注解ID列表" },
				x: { type: "number", description: "add时左上角X坐标mm" },
				y: { type: "number", description: "add时左上角Y坐标mm" },
				w: { type: "number", description: "add时宽度mm" },
				h: { type: "number", description: "add时高度mm" },
				remark: { type: "string", description: "add或update的批注说明文字" },
				creator: { type: "string", description: "可选作者名，默认OFDGo" },
				color: { type: "string", description: "add时颜色#RRGGBB或#RRGGBBAA" },
				opacity: { type: "number", description: "add时可选不透明度0至1（高亮默认约0.43）" },
				alpha: { type: "integer", description: "add时可选不透明度0至255（与opacity二选一）" },
			},
			required: ["action"],
		},
		async run(ctx, args) {
			const act = String(args.action || "list");
			if (act === "list") {
				const st = ctx.requireDoc();
				await ctx.ensureFullSource?.();
				const raw = await fetchAllAnnotations(ctx);
				const pageFilter = Number(args.page) > 0 ? clampPage(args.page, st.doc.pageCount, 1) : 0;
				const kindFilter = String(args.kind || "all").toLowerCase();
				const filtered = raw.filter(it => {
					if (pageFilter && Number(it.page) !== pageFilter) return false;
					if (kindFilter && kindFilter !== "all" && normalizeAnnotationKind(it.type, it.subtype) !== kindFilter) return false;
					return true;
				});
				const list = filtered.map(it => ({
					id: it.id,
					page: it.page,
					kind: normalizeAnnotationKind(it.type, it.subtype),
					remark: it.remark || "",
					creator: it.creator || "",
					visible: it.visible !== false,
					x: roundMM(it.x),
					y: roundMM(it.y),
					width: roundMM(it.width),
					height: roundMM(it.height),
				}));
				return { detail: `共${filtered.length}项`, result: { total: filtered.length, annotations: list } };
			}
			await ctx.ensureEditing();
			const now = ctx.getState();
			if (act === "add") {
				const pageIdx = clampPage(args.page, now.doc?.pageCount, now.pageIndex + 1) - 1;
				const rawKind = args.kind !== undefined && args.kind !== null ? String(args.kind).trim().toLowerCase() : "";
				if (rawKind && rawKind !== "note" && rawKind !== "highlight") {
					throw new Error("添加批注仅支持note或highlight，添加水印请使用add_watermark");
				}
				const isHighlight = rawKind === "highlight";
				let alpha = isHighlight ? 110 : 255;
				if (args.alpha !== undefined && args.alpha !== null && args.alpha !== "" && Number.isFinite(Number(args.alpha))) {
					alpha = Math.max(0, Math.min(255, Math.round(Number(args.alpha))));
				} else if (args.opacity !== undefined && args.opacity !== null && args.opacity !== "" && Number.isFinite(Number(args.opacity))) {
					alpha = Math.max(0, Math.min(255, Math.round(Number(args.opacity) * 255)));
				} else {
					const parsedA = parseHexAlpha(args.color);
					if (parsedA !== null) alpha = parsedA;
				}
				const payload = {
					kind: isHighlight ? "highlight" : "note",
					pages: String(pageIdx + 1),
					x: finiteCoord(args.x, 20),
					y: finiteCoord(args.y, 20),
					width: Math.max(4, Number(args.w ?? args.width) || 30),
					height: Math.max(4, Number(args.h ?? args.height) || 8),
					color: args.color || (isHighlight ? "#fde047" : "#0f766e"),
					alpha,
					text: String(args.remark || ""),
					creator: String(args.creator || "OFDGo"),
				};
				const ok = await ctx.changeDocument("ofdgoWriteAnnotation", pageIdx, JSON.stringify(payload), null, null);
				if (!ok) throw new Error("添加批注失败");
				const createdID = ctx.getState().lastChangedIDs?.[0] || "";
				await ctx.navigatePage(pageIdx);
				return { detail: `第${pageIdx + 1}页`, result: { ok: true, page: pageIdx + 1, ...(createdID ? { id: createdID } : {}) } };
			}
			if (act === "update") {
				const id = String(args.id || "").trim().replace(/^annotation:/, "");
				if (!id) throw new Error("缺少注解ID");
				const pageIdx = clampPage(args.page, now.doc?.pageCount, now.pageIndex + 1) - 1;
				const cur = await ctx.callWASM("ofdgoReadAnnotation", pageIdx, id).catch(() => ({}));
				const remark = args.remark !== undefined ? String(args.remark) : String(cur?.remark || "");
				const creator = args.creator !== undefined ? String(args.creator) : String(cur?.creator || "OFDGo");
				const ok = await ctx.changeDocument("ofdgoChangeAnnotations", pageIdx, [id], "update", remark, creator);
				if (!ok) throw new Error("修改批注失败");
				await ctx.navigatePage(pageIdx);
				return { detail: `第${pageIdx + 1}页`, result: { ok: true, page: pageIdx + 1, id } };
			}
			if (act === "delete") {
				const directIDs = [];
				if (Array.isArray(args.ids)) {
					for (const v of args.ids) {
						const s = String(v || "").trim().replace(/^annotation:/, "");
						if (s && !directIDs.includes(s)) directIDs.push(s);
					}
				}
				const singleID = String(args.id || "").trim().replace(/^annotation:/, "");
				if (singleID && !directIDs.includes(singleID)) directIDs.unshift(singleID);
				if (directIDs.length) {
					const pageIdx = clampPage(args.page, now.doc?.pageCount, now.pageIndex + 1) - 1;
					const ok = await ctx.changeDocument("ofdgoChangeAnnotations", pageIdx, directIDs, "delete");
					if (!ok) throw new Error("删除批注失败");
					return { detail: `共${directIDs.length}项`, result: { ok: true, page: pageIdx + 1, deleted: directIDs.length } };
				}
				const kindFilter = String(args.kind || "").toLowerCase();
				if (!kindFilter) throw new Error("请提供注解ID或要清除的kind类型");
				const raw = await fetchAllAnnotations(ctx);
				const total = now.doc?.pageCount || 1;
				const pageSet = Number(args.page) > 0 ? new Set([clampPage(args.page, total, 1)]) : parsePageScopeSet(args.pages, total);
				const grouped = new Map();
				let totalDeleted = 0;
				for (const it of raw) {
					const pNum = Number(it.page) || 0;
					if (pNum < 1) continue;
					if (pageSet && !pageSet.has(pNum)) continue;
					if (kindFilter !== "all" && normalizeAnnotationKind(it.type, it.subtype) !== kindFilter) continue;
					const pIdx = pNum - 1;
					if (!grouped.has(pIdx)) grouped.set(pIdx, []);
					grouped.get(pIdx).push(String(it.id));
					totalDeleted++;
				}
				if (!totalDeleted) return { detail: "共0项", result: { ok: true, deleted: 0 } };
				const groups = [...grouped.entries()].map(([page, ids]) => ({ page, ids }));
				const ok = groups.length === 1
					? await ctx.changeDocument("ofdgoChangeAnnotations", groups[0].page, groups[0].ids, "delete")
					: await ctx.changeDocument("ofdgoChangeAnnotations", 0, [], "deleteBatch", JSON.stringify(groups));
				if (!ok) throw new Error("删除批注失败");
				return { detail: `共${totalDeleted}项`, result: { ok: true, deleted: totalDeleted, pages: groups.length } };
			}
			throw new Error(`不支持的批注操作：${act}`);
		},
	},
	{
		name: "add_watermark",
		label: () => "添加水印",
		description: "在指定页范围添加文字水印（支持平铺、角度、透明度与字号颜色；查询或清除水印请用manage_annotations）。",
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
			if (!font.bytes) throw missingFontError();
			const text = String(args.text || "").trim();
			if (!text) throw new Error("缺少水印文字");
			const now = ctx.getState();
			const total = now.doc?.pageCount || 1;
			const size = ptToMM(args.size ?? args.fontSize) || ptToMM(36);
			const payload = {
				kind: "watermark",
				pages: String(args.pages || "").trim() || (total > 1 ? `1-${total}` : "1"),
				text,
				color: args.color || "#88929a",
				size,
				alpha: Math.max(10, Math.min(255, Math.round(Number(args.alpha) || 50))),
				angle: finiteCoord(args.angle, -35),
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
		label: a => a?.action === "list" ? "读取眉脚" : a?.action === "remove" ? "清除眉脚" : "应用眉脚",
		description: "查询、应用或清除托管页眉、页脚、分隔线、首页/奇偶页不同眉脚及动态占位符({page}/{total}/{date}/{title}/{author}/{filename}/{heading}/{heading1}/{bates})。",
		parameters: {
			type: "object",
			properties: {
				action: { type: "string", enum: ["list", "apply", "remove"], description: "默认apply" },
				ruleID: { type: "string", description: "remove时可选指定规则ID，留空清除全部" },
				pages: { type: "string", description: "页码范围如1-5，留空为全部" },
				font: { type: "string", description: "可选眉脚字体名" },
				fontSize: { type: "number", description: "可选眉脚字号pt" },
				color: { type: "string", description: "可选眉脚颜色（支持#RRGGBB或#RRGGBBAA）" },
				differentFirst: { type: "boolean", description: "为true时首页单独设置或隐藏眉脚" },
				differentOddEven: { type: "boolean", description: "为true时奇偶页分别使用常规(奇数)与even(偶数)槽位" },
				overlap: { type: "string", enum: ["overlay", "shrink", "overwrite"], description: "与正文重叠处理：overlay叠加/shrink缩页避让/overwrite覆写" },
				pageStart: { type: "integer", description: "起始页码，默认1" },
				pageStyle: { type: "string", enum: ["arabic", "padded", "chinese", "chineseUpper", "romanUpper", "romanLower", "alphaUpper", "alphaLower"] },
				headerLeft: { type: "string" },
				headerCenter: { type: "string" },
				headerRight: { type: "string" },
				footerLeft: { type: "string" },
				footerCenter: { type: "string" },
				footerRight: { type: "string" },
				firstHeaderLeft: { type: "string" },
				firstHeaderCenter: { type: "string" },
				firstHeaderRight: { type: "string" },
				firstFooterLeft: { type: "string" },
				firstFooterCenter: { type: "string" },
				firstFooterRight: { type: "string" },
				evenHeaderLeft: { type: "string" },
				evenHeaderCenter: { type: "string" },
				evenHeaderRight: { type: "string" },
				evenFooterLeft: { type: "string" },
				evenFooterCenter: { type: "string" },
				evenFooterRight: { type: "string" },
				headerLine: { type: "string", enum: ["none", "solid", "dashed", "double"] },
				footerLine: { type: "string", enum: ["none", "solid", "dashed", "double"] },
				batesPrefix: { type: "string" },
				batesStart: { type: "integer" },
				batesDigits: { type: "integer" },
			},
		},
		async run(ctx, args) {
			const act = String(args.action || "apply").trim().toLowerCase();
			if (act === "list") {
				ctx.requireDoc();
				await ctx.ensureFullSource?.();
				const res = await ctx.callWASM("ofdgoListHeaderFooter");
				const rules = Array.isArray(res?.rules) ? res.rules : [];
				return { detail: `共${rules.length}项`, result: { total: rules.length, rules } };
			}
			if (act !== "apply" && act !== "remove") throw new Error(`不支持的眉脚操作：${args.action}`);
			await ctx.ensureEditing();
			if (act === "remove") {
				const ok = await ctx.changeDocument("ofdgoHeaderFooterAction", "remove", JSON.stringify({ ruleID: args.ruleID || "" }));
				if (!ok) throw new Error("清除眉脚失败");
				return { detail: "已清除", result: { ok: true } };
			}
			const font = await ctx.resolveFont(args.font || "");
			if (!nativeHost && !font.fontID && !font.bytes) throw missingFontError();
			const footerFont = font.fontID || (font.bytes ? "__same_as_header__" : "");
			const rule = buildHeaderFooterRuleSpec(args, font.fontID, footerFont);
			if (!rule) throw new Error("请至少填写页眉、页脚文本或分隔线");
			const curFileName = ctx.getState().fileName || "";
			if (!rule.filename && curFileName) rule.filename = curFileName;
			const ok = await ctx.changeDocument("ofdgoHeaderFooterAction", "apply", JSON.stringify(rule), font.bytes, null);
			if (!ok) throw new Error("应用眉脚失败");
			const now = ctx.getState();
			const rules = Array.isArray(now.lastHeaderFooterResult?.rules) ? now.lastHeaderFooterResult.rules : [];
			return { detail: formatPageScope(args.pages, now.doc?.pageCount || 1), result: { ok: true, rules: rules.length, ruleIDs: rules.map(r => r.id).filter(Boolean) } };
		},
	},
	{
		name: "manage_pages",
		label: a => ({ add: "新增页面", copy: "复制页面", delete: "删除页面", rotate: "旋转页面", resize: "调整尺寸", move: "移动页面" }[a?.action] || "编辑页面"),
		description: "增删改页面：add(新增空白页)、copy(复制)、delete(删页)、rotate(旋转90/180/270)、resize(改宽高mm)、move(移动到目标页)。",
		parameters: {
			type: "object",
			properties: {
				action: { type: "string", enum: ["add", "copy", "delete", "rotate", "resize", "move"] },
				pages: { type: "string", description: "页码范围如1,3-4（add时可省）" },
				width: { type: "number", description: "宽mm（add追加至末页且省略沿用当前页宽；resize默认210）" },
				height: { type: "number", description: "高mm（add省略沿用当前页高；resize默认297）" },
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
				const rawW = Number(args.width);
				const rawH = Number(args.height);
				const w = Number.isFinite(rawW) && rawW > 0 ? rawW : curDim.width;
				const h = Number.isFinite(rawH) && rawH > 0 ? rawH : curDim.height;
				ok = await ctx.changeDocument("ofdgoChangePage", "add", curPage, w, h);
			} else {
				const range = String(args.pages || `${curPage + 1}`).trim();
				if (act === "copy" || act === "delete") {
					ok = await ctx.changeDocument("ofdgoBatchPages", act, range);
				} else if (act === "rotate") {
					const hasAngle = args.angle !== undefined && args.angle !== null && String(args.angle).trim() !== "";
					const angle = hasAngle ? Number(args.angle) : 90;
					if (!Number.isFinite(angle)) throw new Error("旋转角度无效");
					ok = await ctx.changeDocument("ofdgoBatchPages", "rotate", range, Math.trunc(angle));
				} else if (act === "resize") {
					const rawW = Number(args.width);
					const rawH = Number(args.height);
					const w = Number.isFinite(rawW) && rawW > 0 ? rawW : 210;
					const h = Number.isFinite(rawH) && rawH > 0 ? rawH : 297;
					ok = await ctx.changeDocument("ofdgoBatchPages", "resize", range, w, h);
				} else if (act === "move") {
					const pageCount = st.doc?.pageCount || 1;
					const tp = Number(args.targetPage);
					if (!Number.isInteger(tp) || tp < 1 || tp > pageCount) throw new Error(`目标页码无效或越界：${args.targetPage}`);
					ok = await ctx.changeDocument("ofdgoBatchPages", "move", range, resolveMoveInsertSlot(range, tp, pageCount));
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
		label: a => ({ add: "新增目录", update: "修改目录", delete: "删除目录", replace: "替换目录", clear: "清空目录" }[a?.action] || "编辑目录"),
		description: "增删改或批量替换/清空文档目录大纲树；add/update/delete使用0基path，replace一步传入完整嵌套items树（page从1开始）。",
		parameters: {
			type: "object",
			properties: {
				action: { type: "string", enum: ["add", "update", "delete", "replace", "clear"] },
				path: { type: "array", items: { type: "integer" }, description: "从0开始的索引路径，如[]或[0,1]" },
				title: { type: "string", description: "节点标题（add/update必传）" },
				page: { type: "integer", description: "目标页码（update省略将清空跳转页码）" },
				items: {
					type: "array",
					description: "replace时的完整目录树数组，每项含title、可选page(1基)与children子数组",
					items: {
						type: "object",
						properties: {
							title: { type: "string" },
							page: { type: "integer" },
							expanded: { type: "boolean" },
							children: { type: "array", items: { type: "object" } },
						},
						required: ["title"],
					},
				},
			},
			required: ["action"],
		},
		async run(ctx, args) {
			await ctx.ensureEditing();
			const countNodes = list => Array.isArray(list) ? list.reduce((acc, it) => acc + 1 + countNodes(it?.children), 0) : 0;
			const act = String(args.action || "").trim();
			const pageCount = ctx.getState().doc?.pageCount || 0;
			const parseStrictInt = raw => {
				if (typeof raw === "number") return Number.isInteger(raw) ? raw : NaN;
				if (typeof raw === "string" && /^-?\d+$/.test(raw.trim())) return Number(raw.trim());
				return NaN;
			};
			const validatePageNumber = rawPage => {
				const p = parseStrictInt(rawPage);
				if (!Number.isInteger(p) || p < 1 || p > pageCount) {
					throw new Error(pageCount > 0 ? `页码超出范围：1-${pageCount}` : "当前文档无页面");
				}
				return p;
			};
			const validateTreePages = items => {
				if (!Array.isArray(items)) return;
				for (const it of items) {
					if (!it || typeof it !== "object") continue;
					if (it.page !== undefined && it.page !== null && it.page !== "") validatePageNumber(it.page);
					if (Array.isArray(it.children)) validateTreePages(it.children);
				}
			};
			if (act === "replace") {
				if (!Array.isArray(args.items) || !args.items.length) throw new Error("缺少目录项列表");
				validateTreePages(args.items);
				const tree = normalizeOutlineTreeInput(args.items);
				if (!tree.length) throw new Error("缺少有效目录标题");
				const ok = await ctx.changeDocument("ofdgoChangeOutline", "replace", [], JSON.stringify(tree), -1);
				if (!ok) throw new Error("替换目录失败");
				const total = countNodes(ctx.getState().doc?.outlines);
				return { detail: `共${total}项`, result: { ok: true, total } };
			}
			if (act === "clear") {
				const ok = await ctx.changeDocument("ofdgoChangeOutline", "clear", [], "", -1);
				if (!ok) throw new Error("清空目录失败");
				return { detail: "已清空", result: { ok: true, total: 0 } };
			}
			if (act !== "add" && act !== "update" && act !== "delete") {
				throw new Error(`不支持的目录操作：${act}`);
			}
			if (args.path !== undefined && args.path !== null) {
				if (!Array.isArray(args.path) || args.path.some(n => { const v = parseStrictInt(n); return !Number.isInteger(v) || v < 0; })) {
					throw new Error("目录路径必须为非负整数数组");
				}
			}
			const path = Array.isArray(args.path) ? args.path.map(n => parseStrictInt(n)) : [];
			if ((act === "update" || act === "delete") && !path.length) {
				throw new Error("缺少目录节点路径");
			}
			const title = String(args.title ?? "").trim();
			if ((act === "add" || act === "update") && !title) {
				throw new Error("缺少目录标题");
			}
			let page = -1;
			if (args.page !== undefined && args.page !== null && args.page !== "") {
				page = validatePageNumber(args.page) - 1;
			}
			const ok = await ctx.changeDocument("ofdgoChangeOutline", act, path, title, page);
			if (!ok) throw new Error("目录操作失败");
			const total = countNodes(ctx.getState().doc?.outlines);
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
		description: "全文或指定页文本/正则替换并自动重排（同步支持普通文字、富文本段落、结构化表格单元格与模板页内文字）。",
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
			const query = typeof args.query === "string" ? args.query : "";
			if (!query) throw new Error("缺少查找内容");
			if (typeof args.replacement !== "string") throw new Error("替换内容必须为字符串");
			let pages = [];
			if (args.page !== undefined && args.page !== null && args.page !== "") {
				const pageCount = ctx.getState().doc?.pageCount || 0;
				const p = typeof args.page === "number" ? (Number.isInteger(args.page) ? args.page : NaN) : (typeof args.page === "string" && /^-?\d+$/.test(args.page.trim()) ? Number(args.page.trim()) : NaN);
				if (!Number.isInteger(p) || p < 1 || p > pageCount) {
					throw new Error(pageCount > 0 ? `页码超出范围：1-${pageCount}` : "当前文档无页面");
				}
				pages = [p - 1];
			}
			const opts = { regex: Boolean(args.regex), caseSensitive: Boolean(args.caseSensitive), wholeWord: false, crossLine: true, reflow: true };
			const ok = await ctx.changeDocument("ofdgoReplaceText", pages, query, args.replacement, opts);
			if (!ok) throw new Error("替换失败");
			const res = ctx.getState().lastReplaceResult || {};
			return { detail: `共${res.replaced || 0}处`, result: res };
		},
	},
	{
		name: "update_object",
		label: () => "修改对象",
		description: "原地修改已有对象（支持正文、template:模板对象、复合子对象及签章；改模板影响绑定页）：支持改文字/富文本与frameWidth、图形样式与shapeKind、条码属性、图片/签章换图与裁剪边框、透明度/链接/动作，以及定位缩放、平移、旋转、翻转、错切、层级与对齐分布。",
		parameters: {
			type: "object",
			properties: {
				page: { type: "integer", description: "页码（1基）" },
				id: { type: "string", description: "单个对象ID" },
				ids: { type: "array", items: { type: "string" }, description: "批量操作对象ID列表" },
				text: { type: "string", description: "新文字" },
				runs: RICH_RUNS_SCHEMA,
				font: { type: "string", description: "字体名" },
				fontSize: { type: "number", description: "字号pt" },
				color: { type: "string", description: "文字色#RRGGBB(AA)" },
				bold: { type: "boolean" },
				italic: { type: "boolean" },
				underline: { type: "boolean" },
				strikeout: { type: "boolean" },
				align: { type: "string", enum: ["left", "center", "right", "justify"] },
				lineHeight: { type: "number", description: "行距pt（0为自动）" },
				letterSpacing: { type: "number", description: "字距pt" },
				frameWidth: { type: "number", description: "富文本框宽mm" },
				shiftFollowing: { type: "boolean", description: "改字增高时顺延下方内容，默认true" },
				fill: { type: "boolean", description: "是否填充" },
				fillColor: { type: "string", description: "填充色#RRGGBB(AA)" },
				fillGradient: GRADIENT_SCHEMA,
				stroke: { type: "boolean", description: "是否描边" },
				strokeColor: { type: "string", description: "描边色#RRGGBB(AA)" },
				strokeGradient: GRADIENT_SCHEMA,
				lineWidth: { type: "number", description: "线宽mm" },
				dashPattern: { type: "string", description: "虚线（空/solid实线，dash/dot/dashdot或\"3 2\"）" },
				dashOffset: { type: "number", description: "虚线偏移mm" },
				cap: { type: "string", enum: ["Butt", "Round", "Square"], description: "线帽" },
				join: { type: "string", enum: ["Miter", "Round", "Bevel"], description: "拐角" },
				shapeKind: { type: "string", enum: ["line", "arrow", "double-arrow"], description: "直线/箭头类型" },
				barcodeKind: { type: "string", enum: ["qr", "code128", "ean13", "pdf417"], description: "条码类型" },
				barcodeContent: { type: "string", description: "条码内容" },
				errorLevel: { type: "string", description: "条码纠错级别（qr为L/M/Q/H，pdf417为0-8）" },
				showText: { type: "boolean", description: "一维条码是否显示下方明文" },
				foreground: { type: "string", description: "条码前景色#RRGGBB(AA)" },
				background: { type: "string", description: "条码背景色#RRGGBB(AA)或transparent" },
				opacity: { type: "number", description: "不透明度0至1" },
				borderStyle: {
					type: "object",
					description: "图片边框（null或enabled:false清除）",
					properties: {
						enabled: { type: "boolean" },
						lineWidth: { type: "number", description: "线宽mm" },
						horizontalRadius: { type: "number", description: "水平圆角mm" },
						verticalRadius: { type: "number", description: "垂直圆角mm" },
						color: { type: "string", description: "边框色#RRGGBB(AA)" },
					},
				},
				link: {
					type: "object",
					description: "点击链接（null或clear:true清除；uri外链或1基page跳页）",
					properties: {
						clear: { type: "boolean", description: "true清除" },
						uri: { type: "string", description: "外部网址" },
						base: { type: "string", description: "基础URL" },
						target: { type: "string", description: "打开目标" },
						page: { type: "integer", description: "目标页（1基）" },
						type: { type: "string", enum: ["XYZ", "Fit", "FitH", "FitV", "FitR"], description: "视图类型" },
						left: { type: "number" },
						top: { type: "number" },
						right: { type: "number" },
						bottom: { type: "number" },
						zoom: { type: "number" },
					},
				},
				actions: {
					type: "array",
					description: "替换动作列表（[]清空；支持uri/page/bookmark/attachID）",
					items: {
						type: "object",
						properties: {
							event: { type: "string", description: "事件，默认CLICK" },
							uri: { type: "string" },
							base: { type: "string" },
							target: { type: "string" },
							page: { type: "integer" },
							type: { type: "string", enum: ["XYZ", "Fit", "FitH", "FitV", "FitR"] },
							left: { type: "number" },
							top: { type: "number" },
							right: { type: "number" },
							bottom: { type: "number" },
							zoom: { type: "number" },
							bookmark: { type: "string" },
							attachID: { type: "string" },
							newWindow: { type: "boolean" },
						},
					},
				},
				replaceImage: { type: "string", description: "换图为已贴图ref（如img_1，可配fit）" },
				x: { type: "number", description: "绝对X坐标mm" },
				y: { type: "number", description: "绝对Y坐标mm" },
				width: { type: "number", description: "宽度mm（直线为水平向量；富文本单传转frameWidth）" },
				height: { type: "number", description: "高度mm（直线为垂直向量；富文本不支持）" },
				dx: { type: "number", description: "水平位移mm" },
				dy: { type: "number", description: "垂直位移mm" },
				angle: { type: "number", description: "顺时针相对旋转（度）" },
				flip: { type: "string", enum: ["horizontal", "vertical"], description: "镜像翻转" },
				skewX: { type: "number", description: "水平错切（度）" },
				skewY: { type: "number", description: "垂直错切（度）" },
				order: { type: "string", enum: ["top", "bottom", "up", "down", "front", "back", "forward", "backward"], description: "图层顺序" },
				alignObjects: { type: "string", enum: ["left", "center", "right", "top", "middle", "bottom"], description: "对齐（单对象对页/多对象互齐）" },
				distribute: { type: "string", enum: ["horizontal", "vertical"], description: "等距分布（>=3项）" },
				fit: { type: "string", enum: ["contain", "cover"], description: "图片适配" },
				crop: {
					type: "object",
					description: "图片裁剪框mm",
					properties: { x: { type: "number" }, y: { type: "number" }, w: { type: "number" }, h: { type: "number" } },
				},
				resetCrop: { type: "boolean", description: "还原裁剪" },
			},
			required: ["page"],
		},
		async run(ctx, args) {
			await ctx.ensureEditing();
			const st = ctx.getState();
			const pageIdx = clampPage(args.page, st.doc?.pageCount, 1) - 1;
			const targetIDs = [];
			if (Array.isArray(args.ids)) {
				for (const v of args.ids) {
					const s = String(v || "").trim();
					if (s && !targetIDs.includes(s)) targetIDs.push(s);
				}
			}
			const singleID = String(args.id || "").trim();
			if (singleID && !targetIDs.includes(singleID)) targetIDs.unshift(singleID);
			if (!targetIDs.length) throw new Error("缺少对象ID");
			const primaryID = targetIDs[0];
			const objsRes = await ctx.callWASM("ofdgoObjectDetail", pageIdx, targetIDs);
			const objMap = new Map((objsRes?.objects || []).map(o => [o.id, o]));
			let hitIDs = targetIDs.filter(tid => objMap.has(tid));
			if (!hitIDs.length) throw new Error("未找到指定对象");
			let mainID = objMap.has(primaryID) ? primaryID : hitIDs[0];
			const found = objMap.get(mainID);
			const curBox = found;
			const ops = [];
			const fontRecoverySpecs = [];
			let requested = false;
			let unsupported = false;
			let noopPos = false;
			let fitApplied = false;
			let singleTracked = false;
			let groupTracked = false;
			let replacedSigMain = false;
			let singleIDChanged = false;
			const effectiveScopeIDs = ids => (replacedSigMain ? ids.map(id => (id === mainID ? "0" : id)) : ids);
			const singleRef = () => (singleTracked && hitIDs.length === 1 ? {} : { id: mainID });
			const groupRef = () => (groupTracked || (singleTracked && hitIDs.length === 1) ? {} : { ids: hitIDs });
			const assertOpScope = (op, ids) => {
				const target = resolveObjectScope(effectiveScopeIDs(ids));
				const singleSig = target.mode === "selection" && ids.length === 1 && ids[0].startsWith("signature:") && (op === "crop" || op === "resetCrop" || op === "image");
				if (target.mode === "selection" && !singleSig) {
					if (op === "order") throw new Error("跨容器混选不支持调整图层顺序，请仅传入同一容器内的对象ID");
					if (op === "group") throw new Error("跨容器混选不支持组合或解组，请仅传入同一容器内的对象ID");
					if (["text", "resetCrop", "crop", "fit", "reshape", "line", "image"].includes(op)) throw new Error("当前操作不支持多容器混选");
				}
			};
			const repImageRef = args.replaceImage !== undefined ? String(args.replaceImage || "").trim() : "";
			if (repImageRef) {
				requested = true;
				assertOpScope("image", [mainID]);
				const att = ctx.getAttachment(repImageRef);
				if (!att?.bytes) throw new Error(`未找到贴图：${repImageRef}`);
				const repFit = args.fit ? String(args.fit) : "";
				ops.push({ op: "image", ...singleRef(), bytes: att.bytes, ...(repFit ? { fit: repFit } : {}) });
				if (repFit) fitApplied = true;
				singleTracked = true;
				if (mainID.startsWith("signature:")) {
					replacedSigMain = true;
					singleIDChanged = true;
				}
			}
			const richWidthOnly = Boolean(found?.richText) && args.frameWidth === undefined && args.width !== undefined && args.height === undefined;
			const effFrameWidth = args.frameWidth !== undefined ? args.frameWidth : (richWidthOnly ? args.width : undefined);
			const hasTextEdit = args.text !== undefined || Array.isArray(args.runs) || args.font !== undefined || args.fontSize !== undefined
				|| args.color !== undefined || typeof args.bold === "boolean" || typeof args.italic === "boolean"
				|| typeof args.underline === "boolean" || typeof args.strikeout === "boolean"
				|| args.align !== undefined || args.lineHeight !== undefined || args.letterSpacing !== undefined || effFrameWidth !== undefined;
			if (hasTextEdit) {
				requested = true;
				const textBefore = ops.length;
				const richIDs = hitIDs.filter(tid => objMap.get(tid)?.richText);
				const plainIDs = hitIDs.filter(tid => !objMap.get(tid)?.richText);
				const forceRich = Array.isArray(args.runs) || effFrameWidth !== undefined;
				const plainTextIDs = plainIDs.filter(tid => objMap.get(tid)?.type === "TextObject");
				const richTargets = forceRich ? (richIDs.length || plainTextIDs.length ? [...richIDs, ...plainTextIDs] : [mainID]) : richIDs;
				if (richTargets.length) {
					for (const tid of richTargets) {
						const itemObj = objMap.get(tid);
						const needReflow = Boolean(!itemObj?.richText && !itemObj?.capabilities?.layoutKnown);
						const snap = await ctx.callWASM("ofdgoGetRichText", pageIdx, tid, needReflow);
						const rt = snap && !snap.unsupported ? (snap.model || (Array.isArray(snap.runs) ? snap : null)) : null;
						if (!rt) throw new Error("当前对象不支持富文本原地修改");
						const m = Array.isArray(snap?.frame?.matrix) && snap.frame.matrix.length === 6 ? snap.frame.matrix : null;
						const scale = m ? m[3] : 1;
						const useSingleParagraphCommit = Boolean(
							needReflow && effFrameWidth && itemObj?.type === "TextObject"
							&& itemObj?.capabilities?.rewriteText !== false
							&& String(itemObj?.text || "").trim().length > 0
							&& (!m || (Math.abs(m[1]) <= 1e-6 && Math.abs(m[2]) <= 1e-6 && m[0] > 1e-6 && m[3] > 1e-6 && Math.abs(m[0] - m[3]) <= 1e-4 * Math.max(m[0], m[3])))
						);
						if (useSingleParagraphCommit && m && Math.abs(scale - 1) > 1e-4) {
							for (const run of rt.runs || []) {
								if (run?.format?.size) run.format.size *= scale;
							}
							if (rt.layout?.lineHeight) rt.layout.lineHeight *= scale;
							if (rt.layout?.letterSpacing) rt.layout.letterSpacing *= scale;
						}
						const binder = makeRichTextFontBinder(ctx);
						const newFontRef = args.font ? await binder.bind(args.font) : "";
						const firstFmt = rt.runs?.[0]?.format || { font: newFontRef, size: ptToMM(12), color: "#000000", bold: false, italic: false, underline: false, strikeout: false, shadow: false, background: "" };
						const patchFmt = fmt => ({
							...fmt,
							font: newFontRef || fmt.font,
							size: args.fontSize ? ptToMM(args.fontSize) : fmt.size,
							color: args.color ? String(args.color) : fmt.color,
							bold: typeof args.bold === "boolean" ? args.bold : fmt.bold,
							italic: typeof args.italic === "boolean" ? args.italic : fmt.italic,
							underline: typeof args.underline === "boolean" ? args.underline : fmt.underline,
							strikeout: typeof args.strikeout === "boolean" ? args.strikeout : fmt.strikeout,
						});
						if (Array.isArray(args.runs) && args.runs.length) {
							const nextRuns = await buildRichRuns(args.runs, patchFmt(firstFmt), binder);
							if (!nextRuns.length) throw new Error("缺少有效文字片段");
							rt.runs = nextRuns;
						} else if (args.text !== undefined) {
							rt.runs = [{ text: normalizeModelText(String(args.text)), format: patchFmt(firstFmt) }];
						} else {
							rt.runs = (rt.runs || []).map(r => ({ ...r, format: patchFmt(r.format || firstFmt) }));
						}
						rt.layout = { ...(rt.layout || {}) };
						if (args.align) rt.layout.align = String(args.align);
						if (args.lineHeight !== undefined) rt.layout.lineHeight = Number(args.lineHeight) > 0 ? ptToMM(args.lineHeight) : 0;
						if (args.letterSpacing !== undefined) rt.layout.letterSpacing = signedPtToMM(args.letterSpacing);
						if (effFrameWidth) {
							rt.autoWidth = false;
							rt.layout.wrap = true;
						}
						const checkText = rt.runs.map(r => r.text || "").join("");
						const fontsPayload = binder.payload() || [];
						const modelJSON = JSON.stringify(rt);
						if (useSingleParagraphCommit) {
							const frame = {
								x: m ? finiteCoord(m[4], finiteCoord(itemObj?.x, 0)) : finiteCoord(itemObj?.x, 0),
								y: m ? finiteCoord(m[5], finiteCoord(itemObj?.y, 0)) : finiteCoord(itemObj?.y, 0),
								width: Math.max(10, Number(effFrameWidth)),
								height: Math.max(4, (Number(snap?.frame?.height) || 0) * scale || Number(itemObj?.height) || 10),
							};
							const op = { op: "commitParagraph", ids: [tid], model: modelJSON, frame, shiftFollowing: args.shiftFollowing !== false, ...(fontsPayload.length ? { fonts: fontsPayload } : {}) };
							ops.push(op);
							fontRecoverySpecs.push({ kind: "rich", op, checkText, targetItem: { index: pageIdx, paragraphIDs: [tid] } });
							singleIDChanged = true;
							if (hitIDs.length === 1 && tid === mainID) singleTracked = true;
						} else if (needReflow) {
							const op = { op: "richText", id: tid, model: modelJSON, reflow: true, ...(fontsPayload.length ? { fonts: fontsPayload } : {}) };
							ops.push(op);
							fontRecoverySpecs.push({ kind: "rich", op, checkText, targetItem: { index: pageIdx, id: tid } });
							if (effFrameWidth) {
								const opW = { op: "richText", id: tid, model: modelJSON, frameWidth: Math.max(10, Number(effFrameWidth)), shiftFollowing: args.shiftFollowing !== false, ...(fontsPayload.length ? { fonts: fontsPayload } : {}) };
								ops.push(opW);
								fontRecoverySpecs.push({ kind: "rich", op: opW, checkText, targetItem: { index: pageIdx, id: tid } });
							}
						} else {
							const op = {
								op: "richText",
								id: tid,
								model: modelJSON,
								shiftFollowing: args.shiftFollowing !== false,
								...(effFrameWidth ? { frameWidth: Math.max(10, Number(effFrameWidth)) } : {}),
								...(fontsPayload.length ? { fonts: fontsPayload } : {}),
							};
							ops.push(op);
							fontRecoverySpecs.push({ kind: "rich", op, checkText, targetItem: { index: pageIdx, id: tid } });
						}
					}
				}
				const remainingPlain = plainIDs.filter(tid => !richTargets.includes(tid) && objMap.get(tid)?.type === "TextObject");
				const canReflowID = tid => objMap.get(tid)?.capabilities?.reflow !== false;
				if (remainingPlain.length) {
					if (args.text !== undefined) {
						const nextText = normalizeModelText(String(args.text));
						let explicitFontBytes = null;
						if (args.font) {
							const resolved = await ctx.resolveFont(args.font, { needBytes: true });
							if (!resolved.bytes) throw missingFontError();
							explicitFontBytes = resolved.bytes;
						}
						for (const tid of remainingPlain) {
							assertOpScope("text", [tid]);
							const plainObj = objMap.get(tid);
							const explicitSize = ptToMM(args.fontSize);
							const sizeChanged = Boolean(explicitSize > 0 && (!plainObj?.size || Math.abs(explicitSize - plainObj.size) > 1e-4));
							const hasLayoutChange = args.align !== undefined || args.lineHeight !== undefined || args.letterSpacing !== undefined;
							const needReflow = Boolean(canReflowID(tid) && (sizeChanged || hasLayoutChange || plainObj?.capabilities?.layoutKnown));
							const op = {
								op: "text",
								id: tid,
								text: nextText,
								reflow: needReflow,
								...(explicitSize > 0 ? { size: explicitSize } : {}),
								...(explicitFontBytes ? { fontData: explicitFontBytes } : {}),
								...(args.color ? { color: String(args.color) } : {}),
							};
							ops.push(op);
							if (!explicitFontBytes) {
								fontRecoverySpecs.push({ kind: "plain", op, fontID: plainObj?.font ? String(plainObj.font) : "", checkText: nextText, targetItem: { index: pageIdx, id: tid } });
							}
						}
					}
					if (args.font !== undefined && args.text === undefined) {
						const font = await ctx.resolveFont(args.font, { needBytes: true });
						if (!font.bytes) throw missingFontError();
						ops.push({ op: "styleText", ids: remainingPlain, fontData: font.bytes });
					}
					const fmtPatch = {};
					if (args.fontSize !== undefined && args.text === undefined) fmtPatch.size = ptToMM(args.fontSize);
					if (args.color !== undefined && args.text === undefined) fmtPatch.color = String(args.color);
					if (typeof args.bold === "boolean") fmtPatch.bold = args.bold;
					if (typeof args.italic === "boolean") fmtPatch.italic = args.italic;
					if (typeof args.underline === "boolean") fmtPatch.underline = args.underline;
					if (typeof args.strikeout === "boolean") fmtPatch.strikeout = args.strikeout;
					if (Object.keys(fmtPatch).length) {
						const affectsMetrics = fmtPatch.size !== undefined || fmtPatch.bold !== undefined || fmtPatch.italic !== undefined;
						const reflowIDs = affectsMetrics ? remainingPlain.filter(tid => objMap.get(tid)?.capabilities?.layoutKnown && canReflowID(tid)) : [];
						const keepIDs = reflowIDs.length ? remainingPlain.filter(tid => !reflowIDs.includes(tid)) : remainingPlain;
						if (keepIDs.length) ops.push({ op: "formatText", ids: keepIDs, patch: JSON.stringify(fmtPatch), reflow: false });
						if (reflowIDs.length) ops.push({ op: "formatText", ids: reflowIDs, patch: JSON.stringify(fmtPatch), reflow: true });
					}
					if (args.align !== undefined || args.lineHeight !== undefined || args.letterSpacing !== undefined) {
						const layoutPatch = {};
						if (args.align) layoutPatch.align = String(args.align);
						if (args.lineHeight !== undefined) layoutPatch.lineHeight = Number(args.lineHeight) > 0 ? ptToMM(args.lineHeight) : 0;
						if (args.letterSpacing !== undefined) layoutPatch.letterSpacing = signedPtToMM(args.letterSpacing);
						ops.push({ op: "layoutText", ids: remainingPlain, patch: JSON.stringify(layoutPatch) });
					}
				}
				if (ops.length === textBefore) unsupported = true;
			}
			const fillGradient = normalizeGradientInput(args.fillGradient);
			const strokeGradient = normalizeGradientInput(args.strokeGradient);
			const hasPathStyle = typeof args.fill === "boolean" || args.fillColor !== undefined || Boolean(fillGradient)
				|| typeof args.stroke === "boolean" || args.strokeColor !== undefined || Boolean(strokeGradient) || args.lineWidth !== undefined;
			const allPathTargets = hitIDs.length > 0 && hitIDs.every(id => objMap.get(id)?.type === "PathObject");
			let opacityValue = null;
			if (args.opacity !== undefined) {
				if (args.opacity === null || args.opacity === "" || !Number.isFinite(Number(args.opacity))) {
					throw new Error("opacity参数无效，须为0至1之间的数字");
				}
				opacityValue = Math.max(0, Math.min(1, Number(args.opacity)));
			}
			let opacityMerged = false;
			if (hasPathStyle) {
				requested = true;
				const curShapeKind = curBox?.shape || curBox?.oriented?.kind || "";
				const isOpenPath = hitIDs.length > 1 && allPathTargets
					? hitIDs.every(id => {
						const itemObj = objMap.get(id);
						return OPEN_SHAPES.has(itemObj?.shape || itemObj?.oriented?.kind || "");
					})
					: OPEN_SHAPES.has(curShapeKind);
				const effFillGrad = isOpenPath ? null : fillGradient;
				const effFill = isOpenPath ? null : (typeof args.fill === "boolean" ? args.fill : (effFillGrad ? true : null));
				const effFillColor = isOpenPath ? null : (args.fillColor !== undefined ? String(args.fillColor) : null);
				const effStroke = typeof args.stroke === "boolean" ? (isOpenPath && !args.stroke ? null : args.stroke) : (strokeGradient ? true : null);
				const effStrokeColor = args.strokeColor !== undefined ? String(args.strokeColor) : null;
				const effLineWidth = args.lineWidth !== undefined ? Number(args.lineWidth) : null;
				const paintOp = { op: "paint", ...groupRef() };
				let hasEffectivePaint = false;
				if (effFill !== null) { paintOp.fill = effFill; hasEffectivePaint = true; }
				if (effFillColor !== null) { paintOp.fillColor = effFillColor; hasEffectivePaint = true; }
				if (effStroke !== null) { paintOp.stroke = effStroke; hasEffectivePaint = true; }
				if (effStrokeColor !== null) { paintOp.strokeColor = effStrokeColor; hasEffectivePaint = true; }
				if (effLineWidth !== null) { paintOp.lineWidth = effLineWidth; hasEffectivePaint = true; }
				if (effFillGrad) { paintOp.fillGradient = JSON.stringify(effFillGrad); hasEffectivePaint = true; }
				if (strokeGradient) { paintOp.strokeGradient = JSON.stringify(strokeGradient); hasEffectivePaint = true; }
				if (hasEffectivePaint) {
					if (opacityValue !== null && allPathTargets) {
						paintOp.opacity = opacityValue;
						opacityMerged = true;
					}
					ops.push(paintOp);
				} else {
					unsupported = true;
				}
			}
			const styleObj = {};
			if (opacityValue !== null && !opacityMerged) {
				styleObj.alpha = Math.max(0, Math.min(255, Math.round(opacityValue * 255)));
			}
			if (args.dashPattern !== undefined) {
				const rawDash = String(args.dashPattern || "").trim();
				const presetKey = rawDash.toLowerCase();
				styleObj.dashPattern = presetKey in DASH_PRESETS ? DASH_PRESETS[presetKey] : rawDash;
			}
			if (args.dashOffset !== undefined && Number.isFinite(Number(args.dashOffset))) {
				styleObj.dashOffset = Math.max(0, Number(args.dashOffset));
			}
			if (args.cap !== undefined) {
				const mappedCap = CAP_MAP[String(args.cap || "").trim().toLowerCase()];
				if (!mappedCap) throw new Error("线帽参数无效，须为Butt、Round或Square");
				styleObj.cap = mappedCap;
			}
			if (args.join !== undefined) {
				const mappedJoin = JOIN_MAP[String(args.join || "").trim().toLowerCase()];
				if (!mappedJoin) throw new Error("拐角参数无效，须为Miter、Round或Bevel");
				styleObj.join = mappedJoin;
			}
			if (args.borderStyle !== undefined) {
				styleObj.borderStyle = normalizeBorderStyleInput(args.borderStyle);
			}
			if (args.link !== undefined) {
				styleObj.link = normalizeObjectLinkInput(args.link, st.doc?.pages || []);
			}
			if (Object.keys(styleObj).length) {
				requested = true;
				const styleBefore = ops.length;
				const hasAppearanceOnly = "borderStyle" in styleObj || "link" in styleObj;
				if (hasAppearanceOnly && resolveObjectScope(effectiveScopeIDs(hitIDs)).mode === "selection") {
					const basicStyle = {};
					for (const k of ["alpha", "dashPattern", "dashOffset", "cap", "join"]) {
						if (k in styleObj) basicStyle[k] = styleObj[k];
					}
					const styleGroups = new Map();
					for (const id of hitIDs) {
						const effID = replacedSigMain && id === mainID ? "0" : id;
						const [[groupKey] = []] = groupIDsByContainer([effID]);
						if (!groupKey) continue;
						if (!styleGroups.has(groupKey)) styleGroups.set(groupKey, []);
						styleGroups.get(groupKey).push(id);
					}
					for (const [groupKey, groupIDs] of styleGroups) {
						if (groupKey.startsWith("special:")) {
							if (groupKey === "special:annotation" && Object.keys(basicStyle).length) {
								ops.push({ op: "style", ids: groupIDs, style: basicStyle });
							}
							continue;
						}
						ops.push({ op: "style", ids: groupIDs, style: styleObj });
					}
				} else {
					ops.push({ op: "style", ...groupRef(), style: styleObj });
				}
				if (ops.length === styleBefore) unsupported = true;
			}
			if (args.actions !== undefined) {
				requested = true;
				const normalizedActions = normalizeObjectActionsInput(args.actions, st.doc?.pages || []);
				ops.push({ op: "actions", ...groupRef(), actions: JSON.stringify(normalizedActions) });
			}
			if (args.resetCrop) {
				requested = true;
				assertOpScope("resetCrop", [mainID]);
				ops.push({ op: "resetCrop", ...singleRef() });
			}
			if (args.crop && typeof args.crop === "object") {
				requested = true;
				assertOpScope("crop", [mainID]);
				const c = args.crop;
				ops.push({ op: "crop", ...singleRef(), x: Number(c.x) || 0, y: Number(c.y) || 0, width: Math.max(1, Number(c.w) || 10), height: Math.max(1, Number(c.h) || 10) });
			}
			if (args.fit && !fitApplied) {
				requested = true;
				assertOpScope("fit", [mainID]);
				ops.push({ op: "fit", ...singleRef(), fit: String(args.fit) });
			}
			const hasBarcodeEdit = args.barcodeKind !== undefined || args.barcodeContent !== undefined
				|| args.errorLevel !== undefined || typeof args.showText === "boolean"
				|| args.foreground !== undefined || args.background !== undefined;
			const nextLineKind = args.shapeKind !== undefined ? String(args.shapeKind || "").trim().toLowerCase() : "";
			const hasAbsSize = (!richWidthOnly && args.width !== undefined) || args.height !== undefined;
			const hasAbsPos = args.x !== undefined || args.y !== undefined;
			const hasExistingTransform = Boolean(curBox?.barcode?.hasTransform) || Math.abs(Number(curBox?.angle) || 0) > 1e-4 || Boolean(curBox?.oriented);
			let geomHandled = false;
			if (hasBarcodeEdit) {
				requested = true;
				const barcodeTargets = hitIDs.filter(tid => (tid === mainID ? (curBox?.barcode || objMap.get(tid)?.barcode) : objMap.get(tid)?.barcode));
				if (!barcodeTargets.length) {
					unsupported = true;
				} else {
					const mergeBox = hitIDs.length === 1 && barcodeTargets.length === 1 && (hasAbsPos || hasAbsSize) && !nextLineKind && !hasExistingTransform;
					const patch = {
						kind: args.barcodeKind,
						content: args.barcodeContent,
						errorLevel: args.errorLevel,
						showText: args.showText,
						foreground: args.foreground,
						background: args.background,
					};
					if (mergeBox) {
						const opts = buildBarcodeOptions(patch, curBox?.barcode || objMap.get(mainID)?.barcode);
						const nx = args.x !== undefined ? finiteCoord(args.x, curBox.x) : curBox.x;
						const ny = args.y !== undefined ? finiteCoord(args.y, curBox.y) : curBox.y;
						const rawW = Number(args.width);
						const rawH = Number(args.height);
						const hasW = args.width !== undefined && Number.isFinite(rawW) && rawW > 0;
						const hasH = args.height !== undefined && Number.isFinite(rawH) && rawH > 0;
						let nw = hasW ? Math.max(4, rawW) : Math.max(4, Number(curBox.width) || 30);
						let nh = hasH ? Math.max(4, rawH) : Math.max(4, Number(curBox.height) || 30);
						if (opts.kind === "qr" && hasW !== hasH) {
							if (hasW) nh = nw;
							else nw = nh;
						}
						ops.push({ op: "barcode", ...singleRef(), x: nx, y: ny, width: nw, height: nh, options: JSON.stringify(opts) });
						geomHandled = true;
					} else {
						for (const tid of barcodeTargets) {
							const prevBC = tid === mainID ? (curBox?.barcode || objMap.get(tid)?.barcode) : objMap.get(tid)?.barcode;
							const opts = buildBarcodeOptions(patch, prevBC);
							ops.push({ op: "barcode", id: tid, options: JSON.stringify(opts) });
						}
					}
				}
			}
			if (nextLineKind) {
				requested = true;
				if (!LINE_SHAPES.has(nextLineKind)) throw new Error("直线箭头类型须为line、arrow或double-arrow");
				if (hitIDs.length !== 1 || !LINE_SHAPES.has(curBox?.shape)) throw new Error("仅支持修改单个直线或箭头对象的箭头类型");
				assertOpScope("line", [mainID]);
				const g = curBox.geometry || { x: curBox.x, y: curBox.y, width: curBox.width, height: curBox.height };
				const nx = args.x !== undefined ? finiteCoord(args.x, g.x) : g.x;
				const ny = args.y !== undefined ? finiteCoord(args.y, g.y) : g.y;
				const nw = args.width !== undefined ? finiteCoord(args.width, g.width) : g.width;
				const nh = args.height !== undefined ? finiteCoord(args.height, g.height) : g.height;
				if (!(Math.hypot(nw, nh) > 1e-6)) throw new Error("直线长度必须大于0");
				ops.push({ op: "line", ...singleRef(), x: nx, y: ny, width: nw, height: nh, shapeKind: nextLineKind });
				geomHandled = true;
			}
			if (!geomHandled && hasAbsSize && curBox) {
				requested = true;
				if (hitIDs.length === 1 && LINE_SHAPES.has(curBox.shape)) {
					assertOpScope("reshape", [mainID]);
					const g = curBox.geometry || { x: curBox.x, y: curBox.y, width: curBox.width, height: curBox.height };
					const nx = args.x !== undefined ? finiteCoord(args.x, g.x) : g.x;
					const ny = args.y !== undefined ? finiteCoord(args.y, g.y) : g.y;
					const nw = args.width !== undefined ? finiteCoord(args.width, g.width) : g.width;
					const nh = args.height !== undefined ? finiteCoord(args.height, g.height) : g.height;
					if (!(Math.hypot(nw, nh) > 1e-6)) throw new Error("直线长度必须大于0");
					ops.push({ op: "reshape", ...singleRef(), x: nx, y: ny, width: nw, height: nh });
				} else if (hitIDs.length === 1 && curBox.barcode && !hasExistingTransform) {
					const opts = buildBarcodeOptions({}, curBox.barcode);
					const nx = args.x !== undefined ? finiteCoord(args.x, curBox.x) : curBox.x;
					const ny = args.y !== undefined ? finiteCoord(args.y, curBox.y) : curBox.y;
					const rawW = Number(args.width);
					const rawH = Number(args.height);
					const hasW = args.width !== undefined && Number.isFinite(rawW) && rawW > 0;
					const hasH = args.height !== undefined && Number.isFinite(rawH) && rawH > 0;
					let nw = hasW ? Math.max(4, rawW) : Math.max(4, Number(curBox.width) || BARCODE_DEFAULTS[opts.kind].width);
					let nh = hasH ? Math.max(4, rawH) : Math.max(4, Number(curBox.height) || BARCODE_DEFAULTS[opts.kind].height);
					if (opts.kind === "qr" && hasW !== hasH) {
						if (hasW) nh = nw;
						else nw = nh;
					}
					ops.push({ op: "barcode", ...singleRef(), x: nx, y: ny, width: nw, height: nh, options: JSON.stringify(opts) });
				} else if (hitIDs.length === 1 && curBox.oriented?.matrix?.length === 6 && curBox.oriented?.box) {
					const [a, b, c, d, e, f] = curBox.oriented.matrix;
					const det = a * d - b * c;
					const sx = Math.hypot(a, b);
					const sy = Math.hypot(c, d);
					const fb = curBox.oriented.box;
					if (Math.abs(det) > 1e-9 && sx > 1e-9 && sy > 1e-9) {
						assertOpScope("reshape", [mainID]);
						const lw = args.width !== undefined ? Math.max(0.2, Number(args.width)) / sx : fb.width;
						const lh = args.height !== undefined ? Math.max(0.2, Number(args.height)) / sy : fb.height;
						let lx = fb.x;
						let ly = fb.y;
						if (args.x !== undefined || args.y !== undefined) {
							const isEllipse = curBox.oriented.kind === "ellipse";
							const halfSpan = (w, h) => isEllipse
								? [Math.hypot(a * w, c * h) / 2, Math.hypot(b * w, d * h) / 2]
								: [(Math.abs(a * w) + Math.abs(c * h)) / 2, (Math.abs(b * w) + Math.abs(d * h)) / 2];
							const [oldRx, oldRy] = halfSpan(fb.width, fb.height);
							const [newRx, newRy] = halfSpan(lw, lh);
							const oldCx = a * (fb.x + fb.width / 2) + c * (fb.y + fb.height / 2) + e;
							const oldCy = b * (fb.x + fb.width / 2) + d * (fb.y + fb.height / 2) + f;
							const curLeft = Number.isFinite(Number(curBox.x)) ? Number(curBox.x) : oldCx - oldRx;
							const curTop = Number.isFinite(Number(curBox.y)) ? Number(curBox.y) : oldCy - oldRy;
							const targetLeft = args.x !== undefined ? finiteCoord(args.x, curLeft) : curLeft;
							const targetTop = args.y !== undefined ? finiteCoord(args.y, curTop) : curTop;
							const newCx = oldCx + (targetLeft - curLeft) + (newRx - oldRx);
							const newCy = oldCy + (targetTop - curTop) + (newRy - oldRy);
							lx = (d * (newCx - e) - c * (newCy - f)) / det - lw / 2;
							ly = (a * (newCy - f) - b * (newCx - e)) / det - lh / 2;
						}
						ops.push({ op: "reshape", ...singleRef(), x: lx, y: ly, width: lw, height: lh, frame: true });
					} else {
						const nx = args.x !== undefined ? finiteCoord(args.x, curBox.x) : curBox.x;
						const ny = args.y !== undefined ? finiteCoord(args.y, curBox.y) : curBox.y;
						const nw = args.width !== undefined ? Math.max(0.2, Number(args.width)) : curBox.width;
						const nh = args.height !== undefined ? Math.max(0.2, Number(args.height)) : curBox.height;
						ops.push({ op: "resize", ...groupRef(), x: nx, y: ny, width: nw, height: nh });
					}
				} else {
					let refBox = curBox;
					if (hitIDs.length > 1) {
						let minX = Infinity, minY = Infinity, maxX = -Infinity, maxY = -Infinity;
						for (const tid of hitIDs) {
							const it = objMap.get(tid);
							const bx = Number(it?.x), by = Number(it?.y), bw = Number(it?.width), bh = Number(it?.height);
							if (Number.isFinite(bx) && Number.isFinite(by) && Number.isFinite(bw) && Number.isFinite(bh)) {
								if (bx < minX) minX = bx;
								if (by < minY) minY = by;
								if (bx + bw > maxX) maxX = bx + bw;
								if (by + bh > maxY) maxY = by + bh;
							}
						}
						if (Number.isFinite(minX) && Number.isFinite(minY)) {
							refBox = { ...curBox, x: minX, y: minY, width: Math.max(0.2, maxX - minX), height: Math.max(0.2, maxY - minY) };
						}
					}
					const nx = args.x !== undefined ? finiteCoord(args.x, refBox.x) : refBox.x;
					const ny = args.y !== undefined ? finiteCoord(args.y, refBox.y) : refBox.y;
					const hasW = args.width !== undefined && args.width !== null && args.width !== "";
					const hasH = args.height !== undefined && args.height !== null && args.height !== "";
					let nw = hasW ? Math.max(0.2, finiteCoord(args.width, refBox.width)) : refBox.width;
					let nh = hasH ? Math.max(0.2, finiteCoord(args.height, refBox.height)) : refBox.height;
					if (hitIDs.length === 1 && FRAMED_SHAPES.has(curBox.shape)) {
						assertOpScope("reshape", [mainID]);
						ops.push({ op: "reshape", ...singleRef(), x: nx, y: ny, width: nw, height: nh });
					} else {
						if (!curBox.capabilities?.stretch && refBox.width > 0 && refBox.height > 0) {
							if (hasW && !hasH) nh = nw * refBox.height / refBox.width;
							else if (hasH && !hasW) nw = nh * refBox.width / refBox.height;
						}
						ops.push({ op: "resize", ...groupRef(), x: nx, y: ny, width: nw, height: nh });
					}
				}
			} else if (!geomHandled && hasAbsPos && curBox) {
				requested = true;
				let refX = curBox.x;
				let refY = curBox.y;
				if (hitIDs.length > 1) {
					let minX = Infinity, minY = Infinity;
					for (const tid of hitIDs) {
						const it = objMap.get(tid);
						const bx = Number(it?.x), by = Number(it?.y);
						if (Number.isFinite(bx) && bx < minX) minX = bx;
						if (Number.isFinite(by) && by < minY) minY = by;
					}
					if (Number.isFinite(minX)) refX = minX;
					if (Number.isFinite(minY)) refY = minY;
				}
				const ddx = args.x !== undefined ? finiteCoord(args.x, refX) - refX : 0;
				const ddy = args.y !== undefined ? finiteCoord(args.y, refY) - refY : 0;
				if (Math.abs(ddx) > 0.001 || Math.abs(ddy) > 0.001) {
					ops.push({ op: "transform", ...groupRef(), dx: ddx, dy: ddy, scale: 1 });
				} else {
					noopPos = true;
				}
			}
			if (Number(args.dx) || Number(args.dy)) {
				requested = true;
				ops.push({ op: "transform", ...groupRef(), dx: Number(args.dx) || 0, dy: Number(args.dy) || 0, scale: 1 });
			}
			if (Number(args.angle)) {
				requested = true;
				ops.push({ op: "rotate", ...groupRef(), angle: Number(args.angle) });
			}
			if (args.flip !== undefined) {
				requested = true;
				const axis = String(args.flip || "").trim().toLowerCase();
				if (axis !== "horizontal" && axis !== "vertical") throw new Error("翻转方向须为horizontal或vertical");
				ops.push({ op: "flip", ...groupRef(), axis });
			}
			const skewX = Number(args.skewX) || 0;
			const skewY = Number(args.skewY) || 0;
			if (Math.abs(skewX) > 1e-6 || Math.abs(skewY) > 1e-6) {
				requested = true;
				const kx = Math.tan(skewX * Math.PI / 180);
				const ky = Math.tan(skewY * Math.PI / 180);
				if (!Number.isFinite(kx) || !Number.isFinite(ky) || Math.abs(1 - kx * ky) <= 1e-4) throw new Error("倾斜角度组合无效");
				const boxItems = hitIDs.map(tid => objMap.get(tid)).filter(Boolean);
				let minX = Infinity, minY = Infinity, maxX = -Infinity, maxY = -Infinity;
				for (const it of boxItems) {
					const bx = Number(it.x), by = Number(it.y), bw = Number(it.width), bh = Number(it.height);
					if (Number.isFinite(bx) && Number.isFinite(by) && Number.isFinite(bw) && Number.isFinite(bh)) {
						if (bx < minX) minX = bx;
						if (by < minY) minY = by;
						if (bx + bw > maxX) maxX = bx + bw;
						if (by + bh > maxY) maxY = by + bh;
					}
				}
				const cx = Number.isFinite(minX) ? (minX + maxX) / 2 : 0;
				const cy = Number.isFinite(minY) ? (minY + maxY) / 2 : 0;
				ops.push({ op: "matrix", ...groupRef(), matrix: [1, ky, kx, 1, -kx * cy, -ky * cx] });
			}
			if (args.order) {
				requested = true;
				assertOpScope("order", hitIDs);
				const mapped = ORDER_ALIASES[String(args.order).toLowerCase()];
				if (!mapped) throw new Error("层级参数无效");
				ops.push({ op: "order", ...groupRef(), order: mapped });
				groupTracked = true;
			}
			if (args.alignObjects) {
				requested = true;
				ops.push({ op: "align", ...groupRef(), direction: String(args.alignObjects) });
			}
			if (args.distribute) {
				requested = true;
				ops.push({ op: "distribute", ...groupRef(), axis: String(args.distribute) });
			}
			if (!ops.length && (!noopPos || unsupported)) {
				throw new Error(requested || unsupported ? "当前对象不支持所请求的修改属性" : "未提供修改参数");
			}
			if (ops.length) {
				const attemptedFonts = new Set();
				let retriedReflow = false;
				let ok = false;
				while (true) {
					try {
						ok = await ctx.changeDocument("ofdgoApplyObjectOps", pageIdx, ops);
						break;
					} catch (err) {
						if (!retriedReflow && err?.reasonCode === "layoutRequired") {
							const canReflow = tid => objMap.get(tid)?.capabilities?.reflow !== false;
							let upgraded = false;
							for (let i = 0; i < ops.length; i++) {
								const op = ops[i];
								if (op.op === "text" && !op.reflow && canReflow(op.id)) {
									op.reflow = true;
									upgraded = true;
								} else if ((op.op === "formatText" || op.op === "styleText") && !op.reflow && Array.isArray(op.ids)) {
									let isOnlyColor = false;
									if (op.op === "formatText") {
										try {
											const keys = Object.keys(JSON.parse(op.patch || "{}"));
											isOnlyColor = keys.length > 0 && keys.every(k => k === "color");
										} catch {}
									}
									if (isOnlyColor) continue;
									const eligible = op.ids.filter(canReflow);
									if (!eligible.length) continue;
									if (eligible.length === op.ids.length) {
										op.reflow = true;
									} else {
										const rest = op.ids.filter(tid => !canReflow(tid));
										op.ids = rest;
										ops.splice(i + 1, 0, { ...op, ids: eligible, reflow: true });
										i++;
									}
									upgraded = true;
								}
							}
							if (upgraded) {
								retriedReflow = true;
								continue;
							}
						}
						const fontID = err?.missingGlyphs?.fontID;
						if (!fontID || attemptedFonts.has(fontID) || !fontRecoverySpecs.length) throw formatMissingGlyphError(err);
						attemptedFonts.add(fontID);
						const missingChars = String(err.missingGlyphs?.characters || "");
						let patched = false;
						for (let i = 0; i < fontRecoverySpecs.length; i++) {
							const spec = fontRecoverySpecs[i];
							if (spec.kind === "plain" && spec.fontID && spec.fontID !== fontID) continue;
							const probeText = [...new Set([...spec.checkText, ...missingChars])].join("");
							const recovered = await ctx.recoverFont(fontID, probeText, spec.targetItem).catch(() => null);
							if (!recovered?.data) continue;
							if (spec.kind === "plain") {
								spec.op.fontData = recovered.data;
								patched = true;
							} else {
								const list = Array.isArray(spec.op.fonts) ? [...spec.op.fonts] : [];
								if (!list.some(f => f.key === fontID)) {
									list.push({ key: fontID, data: recovered.data });
									spec.op.fonts = list;
									patched = true;
								}
							}
						}
						if (!patched) throw formatMissingGlyphError(err);
					}
				}
				if (!ok) throw new Error("修改对象失败");
				const changedState = ctx.getState();
				const idMap = changedState.lastChangedIDMap;
				const mapOrigID = id => (idMap && typeof idMap === "object" && idMap[id]) ? idMap[id] : id;
				const nextIDs = changedState.lastChangedIDs;
				if (Array.isArray(nextIDs) && nextIDs.length && (hitIDs.length === 1 || groupTracked || nextIDs.length === hitIDs.length)) {
					hitIDs = [...new Set(nextIDs)];
					mainID = hitIDs[0];
				} else if ((singleIDChanged || (idMap && Object.keys(idMap).length)) && idMap && typeof idMap === "object") {
					hitIDs = [...new Set(hitIDs.map(mapOrigID))];
					mainID = hitIDs[0];
				}
			}
			await ctx.navigatePage(pageIdx);
			return { detail: hitIDs.length > 1 ? `共${hitIDs.length}项` : `第${pageIdx + 1}页`, result: { ok: true, page: pageIdx + 1, ids: hitIDs } };
		},
	},
	{
		name: "layout_objects",
		label: a => ({ align: "对齐对象", distribute: "分布对象", copy: "复制对象", group: "组合对象", ungroup: "解组对象" }[a?.action] || "排布对象"),
		description: "精准排布页面对象（支持正文、template:模板页对象、复合子对象、电子签章及跨容器混选）：align对齐、distribute等距分布（至少3项）、copy同页/跨页/跨容器复制（传targetParent粘贴到目标模板或复合容器内）、group同容器组合（至少2项）、ungroup解组单个组合对象。",
		parameters: {
			type: "object",
			properties: {
				action: { type: "string", enum: ["align", "distribute", "copy", "group", "ungroup"] },
				page: { type: "integer", description: "源页码，默认当前页" },
				ids: { type: "array", items: { type: "string" }, description: "目标对象ID数组" },
				alignment: { type: "string", enum: ["left", "center", "right", "top", "middle", "bottom"], description: "align必填" },
				axis: { type: "string", enum: ["horizontal", "vertical"], description: "distribute必填" },
				targetPage: { type: "integer", description: "copy可选目标页码，默认同源页" },
				targetParent: { type: "string", description: "copy可选目标容器ID（如\"template:9\"或复合对象ID，粘贴进目标容器内）" },
				dx: { type: "number", description: "copy水平位移mm，默认0" },
				dy: { type: "number", description: "copy垂直位移mm，默认0" },
			},
			required: ["action", "ids"],
		},
		async run(ctx, args) {
			await ctx.ensureEditing();
			const st = ctx.getState();
			const pageIdx = clampPage(args.page, st.doc.pageCount, st.pageIndex + 1) - 1;
			const ids = [...new Set((Array.isArray(args.ids) ? args.ids : []).map(v => String(v || "").trim()).filter(Boolean))];
			if (!ids.length) throw new Error("缺少对象ID");
			const act = String(args.action || "");
			if (act === "align") {
				const align = String(args.alignment || "").toLowerCase();
				if (!["left", "center", "right", "top", "middle", "bottom"].includes(align)) throw new Error("对齐方式无效");
				const ok = await changePageObjects(ctx, pageIdx, ids, "align", align);
				if (!ok) throw new Error("对齐对象失败");
				await ctx.navigatePage(pageIdx);
				return { detail: `共${ids.length}项`, result: { ok: true, page: pageIdx + 1, count: ids.length, alignment: align } };
			}
			if (act === "distribute") {
				if (ids.length < 3) throw new Error("等距分布至少需要3个对象");
				const axis = String(args.axis || "").toLowerCase();
				if (axis !== "horizontal" && axis !== "vertical") throw new Error("分布方向须为horizontal或vertical");
				const ok = await changePageObjects(ctx, pageIdx, ids, "distribute", axis);
				if (!ok) throw new Error("分布对象失败");
				await ctx.navigatePage(pageIdx);
				return { detail: `共${ids.length}项`, result: { ok: true, page: pageIdx + 1, count: ids.length, axis } };
			}
			if (act === "group") {
				if (ids.length < 2) throw new Error("组合至少需要2个对象");
				const ok = await changePageObjects(ctx, pageIdx, ids, "group", false);
				if (!ok) throw new Error("组合对象失败");
				const groupID = ctx.getState().lastChangedIDs?.[0] || "";
				await ctx.navigatePage(pageIdx);
				return { detail: `共${ids.length}项`, result: { ok: true, page: pageIdx + 1, count: ids.length, ...(groupID ? { objectID: groupID } : {}) } };
			}
			if (act === "ungroup") {
				if (ids.length !== 1) throw new Error("解组仅支持单个组合对象");
				const objsRes = await ctx.callWASM("ofdgoObjectDetail", pageIdx, ids);
				const targetObj = (objsRes?.objects || []).find(o => o.id === ids[0]);
				if (targetObj?.barcode) throw new Error("条码对象不支持解组，请使用update_object修改条码");
				const ok = await changePageObjects(ctx, pageIdx, ids, "group", true);
				if (!ok) throw new Error("解组对象失败");
				const childIDs = Array.isArray(ctx.getState().lastChangedIDs) ? [...ctx.getState().lastChangedIDs] : [];
				await ctx.navigatePage(pageIdx);
				return { detail: `共${childIDs.length}项`, result: { ok: true, page: pageIdx + 1, count: childIDs.length, objectIDs: childIDs } };
			}
			if (act === "copy") {
				const targetIdx = clampPage(args.targetPage, st.doc.pageCount, pageIdx + 1) - 1;
				const targetParent = String(args.targetParent || "").trim();
				const dx = finiteCoord(args.dx, 0);
				const dy = finiteCoord(args.dy, 0);
				const ok = await ctx.changeDocument("ofdgoCopyObjects", ...(targetParent ? [pageIdx, ids, dx, dy, targetIdx, targetParent] : [pageIdx, ids, dx, dy, targetIdx]));
				if (!ok) throw new Error("复制对象失败");
				const createdIDs = Array.isArray(ctx.getState().lastChangedIDs) ? [...ctx.getState().lastChangedIDs] : [];
				await ctx.navigatePage(targetIdx);
				return {
					detail: `第${targetIdx + 1}页`,
					result: { ok: true, sourcePage: pageIdx + 1, targetPage: targetIdx + 1, ...(targetParent ? { targetParent } : {}), count: createdIDs.length, objectIDs: createdIDs },
				};
			}
			throw new Error(`不支持的排布操作：${act}`);
		},
	},
	{
		name: "delete_objects",
		label: () => "删除对象",
		description: "按对象ID批量删除指定页上的正文、图形、图片、表格、template:模板页内对象及复合子对象（删除批注或水印也可改用manage_annotations；删除模板对象会同步影响绑定该模板的所有页）。",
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
			const total = st.doc?.pageCount || 1;
			const pageNum = Number(args.page);
			if (!Number.isInteger(pageNum) || pageNum < 1 || pageNum > total) throw new Error(`页码越界或无效：${args.page}`);
			const pageIdx = pageNum - 1;
			const ids = [...new Set((Array.isArray(args.ids) ? args.ids : []).map(v => String(v || "").trim()).filter(Boolean))];
			if (!ids.length) throw new Error("缺少对象ID");
			const ok = await changePageObjects(ctx, pageIdx, ids, "delete");
			if (!ok) throw new Error("删除对象失败");
			return { detail: `共${ids.length}项`, result: { ok: true, deleted: ids.length } };
		},
	},
	{
		name: "redact_by_pattern",
		label: () => "密文脱敏",
		description: "按关键词或正则对指定页范围或全文执行密文涂黑脱敏（未保存前可撤销）。",
		parameters: {
			type: "object",
			properties: {
				query: { type: "string", description: "敏感词或正则" },
				regex: { type: "boolean" },
				caseSensitive: { type: "boolean", description: "是否区分大小写，默认false" },
				page: { type: "integer", description: "可选单页页码（1基）" },
				pages: { type: "string", description: "可选页码范围如1-3，留空为全部页" },
			},
			required: ["query"],
		},
		async run(ctx, args) {
			await ctx.ensureEditing();
			const query = String(args.query || "").trim();
			if (!query) throw new Error("缺少脱敏关键词或正则");
			const total = ctx.getState().doc?.pageCount || 1;
			let pageIndices = [];
			const hasPage = args.page !== undefined && args.page !== null && String(args.page).trim() !== "";
			const rawPages = typeof args.pages === "string" ? args.pages.trim() : "";
			if (hasPage) {
				const p = Number(args.page);
				if (!Number.isInteger(p) || p < 1 || p > total) throw new Error(`页码超出范围：${args.page}`);
				pageIndices = [p - 1];
			} else if (rawPages) {
				const parsed = await ctx.callWASM("ofdgoParsePageRange", rawPages);
				if (!Array.isArray(parsed) || !parsed.length) throw new Error(`页码范围无效：${rawPages}`);
				pageIndices = parsed;
			}
			const opts = { regex: Boolean(args.regex), caseSensitive: Boolean(args.caseSensitive), wholeWord: false, crossLine: true };
			const ok = await ctx.changeDocument("ofdgoRedactSearch", pageIndices, query, opts, JSON.stringify({ fillColor: "#000000", overlayText: "" }), null);
			if (!ok) throw new Error("脱敏失败");
			const report = ctx.getState().lastRedactReport || {};
			const count = (report.removedText || 0) + (report.maskedImages || 0) + (report.maskedPaths || 0) + (report.removedAnnotations || 0) || (Array.isArray(report.pages) ? report.pages.length : 0);
			return { detail: `共${count}处`, result: report };
		},
	},
	{
		name: "export_document",
		label: () => "导出文档",
		description: "将当前文档或指定页范围导出/转换为OFD、PDF、HTML、DOCX、XLSX、PPTX、XPS、OXPS、PNG、JPG、SVG或TXT，支持压缩等级、内容形态（OFD/PDF/XPS/OXPS矢量/纯图/灰度/黑白扫描防编辑）、HTML版式与Office版式模式。",
		parameters: {
			type: "object",
			properties: {
				format: {
					type: "string",
					enum: ["ofd", "pdf", "html", "docx", "xlsx", "pptx", "xps", "oxps", "png", "jpg", "svg", "txt"],
					description: "目标格式，如html、docx、xlsx、pptx、pdf、ofd",
				},
				contentMode: {
					type: "string",
					enum: ["vector", "image", "gray", "mono"],
					description: "版式文档(ofd/pdf/xps/oxps)内容形态：vector矢量(默认)、image原色纯图、gray灰度纯图、mono黑白纯图（防编辑扫描件）",
				},
				compression: {
					type: "string",
					enum: ["unchanged", "lossless", "light", "medium", "strong"],
					description: "压缩等级：unchanged原始、lossless无损、light轻压、medium均衡、strong强压，默认unchanged",
				},
				htmlMode: {
					type: "string",
					enum: ["auto", "fixed", "flow", "slides"],
					description: "HTML导出版式模式：auto自动、fixed保真、flow流式语义、slides动态演示，默认auto",
				},
				htmlTitle: { type: "string", description: "HTML导出自定义网页标题，留空沿用文档标题" },
				htmlLang: { type: "string", description: "HTML导出文档语言标签如zh-CN、en、ja，留空自动" },
				includeOutline: { type: "boolean", description: "HTML导出是否包含大纲目录导航" },
				includeNotes: { type: "boolean", description: "HTML导出是否包含演讲者备注或批注" },
				interactiveAnimations: { type: "boolean", description: "HTML导出是否启用PPTX交互动画与切换效果" },
				htmlAutoPlayMs: { type: "integer", description: "HTML演示模式自动翻页间隔毫秒数（0关闭）" },
				htmlTextAsPath: { type: "boolean", description: "HTML导出是否将文字转为矢量路径" },
				htmlEmbed: { type: "boolean", description: "HTML导出是否生成适合iframe内嵌的无外框极简页面" },
				ooxLayout: {
					type: "string",
					enum: ["auto", "flow", "exact"],
					description: "Office导出(docx/xlsx/pptx)版式模式：auto自动、flow流式、exact保真，默认auto",
				},
				ooxEmbedFonts: { type: "boolean", description: "Office导出是否尝试嵌入字体（含子集化）" },
				ooxPreserveVectors: { type: "boolean", description: "Office导出是否保留矢量路径，默认true" },
				skipHiddenSlides: { type: "boolean", description: "PPTX源文档导出时是否跳过隐藏幻灯片" },
				ooxExcelFitToWidth: { type: "integer", description: "XLSX源文档导入适应页宽（0默认，1适应1页宽）" },
				ooxExcelAutoLandscape: { type: "boolean", description: "XLSX源文档宽表是否自动横向分页" },
				ooxExcelShowGridLines: { type: "boolean", description: "XLSX源文档是否显式显示或隐藏网格线" },
				ooxExcelEvaluateAutoFilter: { type: "boolean", description: "XLSX源文档是否按自动筛选条件实时隐藏不匹配行" },
				ooxExcelEvaluateFormulasOnOpen: { type: "boolean", description: "XLSX源文档打开时是否强制重算全部公式而非仅读取缓存值" },
				ooxSheetFilter: { type: "array", items: { type: "string" }, description: "XLSX源文档筛选导出的工作表名称列表" },
				ooxIncludeNotesSlides: { type: "boolean", description: "PPTX源文档是否包含备注页" },
				revisionMode: {
					type: "string",
					enum: ["all", "none", "original", "simple", "final"],
					description: "DOCX源文档修订痕迹视图模式：all全部、none无痕、original原始、simple简明、final最终",
				},
				showComments: { type: "boolean", description: "DOCX源文档是否显示批注气泡" },
				outputPassword: { type: "string", description: "可选输出加密口令（支持OFD/PDF/DOCX/XLSX/PPTX），留空不设新口令" },
				keepPassword: { type: "boolean", description: "原文档已加密且未设新口令时是否保留原口令或原证书加密（Office证书加密仅支持在导出Office格式时保留，导出OFD/PDF不可保留）" },
				pages: { type: "string", description: "可选页码范围如1-3,5，留空为全部页" },
				dpi: { type: "number", description: "可选图片或纯图文档导出DPI，如150或300" },
				fallbackRasterDPI: { type: "number", description: "可选复杂图元回退光栅DPI" },
			},
			required: ["format"],
		},
		async run(ctx, args) {
			const st = ctx.requireDoc();
			const format = String(args.format || "").trim().toLowerCase();
			const allowedFormats = new Set(["ofd", "pdf", "html", "docx", "xlsx", "pptx", "xps", "oxps", "png", "jpg", "svg", "txt"]);
			if (!allowedFormats.has(format)) throw new Error(`不支持的目标格式：${format || "空"}`);
			const compressionPreset = String(args.compression || "unchanged").trim().toLowerCase() || "unchanged";
			const compressionMap = {
				unchanged: { mode: 0 },
				lossless: { mode: 1 },
				light: { mode: 2, level: 0 },
				medium: { mode: 2, level: 1 },
				strong: { mode: 2, level: 2 },
			};
			const compression = compressionMap[compressionPreset];
			if (!compression) throw new Error(`无效的压缩等级：${compressionPreset}`);
			const isOOX = format === "docx" || format === "xlsx" || format === "pptx";
			const isHTML = format === "html";
			const isFixedDoc = format === "ofd" || format === "pdf" || format === "xps" || format === "oxps";
			const contentMode = String(args.contentMode || "vector").trim().toLowerCase() || "vector";
			if (!["vector", "image", "gray", "mono"].includes(contentMode)) {
				throw new Error(`无效的内容形态：${contentMode}`);
			}
			if (contentMode !== "vector" && !isFixedDoc) {
				throw new Error(`目标格式${format.toUpperCase()}不支持纯图内容形态`);
			}
			const ooxLayout = isOOX ? (String(args.ooxLayout || "auto").trim().toLowerCase() || "auto") : "";
			if (isOOX && !["auto", "flow", "exact"].includes(ooxLayout)) {
				throw new Error(`无效的Office版式模式：${ooxLayout}`);
			}
			const htmlMode = isHTML ? (String(args.htmlMode || "auto").trim().toLowerCase() || "auto") : "";
			if (isHTML && !["auto", "fixed", "flow", "slides"].includes(htmlMode)) {
				throw new Error(`无效的HTML版式模式：${htmlMode}`);
			}
			const rawPages = String(args.pages || "").trim();
			let indices = null;
			if (rawPages) {
				indices = await ctx.callWASM("ofdgoParsePageRange", rawPages);
				if (!Array.isArray(indices) || !indices.length) throw new Error("页码范围无效");
			}
			const options = { compression };
			if (contentMode !== "vector") options.contentMode = contentMode;
			if (isOOX) {
				options.ooxLayout = ooxLayout;
				options.ooxEmbedFonts = typeof args.ooxEmbedFonts === "boolean" ? args.ooxEmbedFonts : false;
				options.ooxPreserveVectors = typeof args.ooxPreserveVectors === "boolean" ? args.ooxPreserveVectors : true;
			}
			if (isHTML) {
				options.htmlMode = htmlMode;
				if (typeof args.htmlTitle === "string" && args.htmlTitle.trim()) options.htmlTitle = args.htmlTitle.trim();
				if (typeof args.htmlLang === "string" && args.htmlLang.trim()) options.htmlLang = args.htmlLang.trim();
				if (typeof args.includeOutline === "boolean") options.includeOutline = args.includeOutline;
				if (typeof args.includeNotes === "boolean") options.includeNotes = args.includeNotes;
				if (typeof args.interactiveAnimations === "boolean") options.interactiveAnimations = args.interactiveAnimations;
				if (args.htmlAutoPlayMs !== undefined && args.htmlAutoPlayMs !== null) {
					const ms = Number(args.htmlAutoPlayMs);
					if (!Number.isInteger(ms) || ms < 0) throw new Error(`无效的HTML自动播放间隔：${args.htmlAutoPlayMs}`);
					options.htmlAutoPlayMs = ms;
				}
				if (typeof args.htmlTextAsPath === "boolean") options.htmlTextAsPath = args.htmlTextAsPath;
				if (typeof args.htmlEmbed === "boolean") options.htmlEmbed = args.htmlEmbed;
			}
			if (typeof args.skipHiddenSlides === "boolean") options.skipHiddenSlides = args.skipHiddenSlides;
			if (args.ooxExcelFitToWidth !== undefined && args.ooxExcelFitToWidth !== null) {
				const fit = Number(args.ooxExcelFitToWidth);
				if (!Number.isInteger(fit) || fit < 0) throw new Error(`无效的Excel适应页宽值：${args.ooxExcelFitToWidth}`);
				options.ooxExcelFitToWidth = fit;
			}
			if (typeof args.ooxExcelAutoLandscape === "boolean") options.ooxExcelAutoLandscape = args.ooxExcelAutoLandscape;
			if (typeof args.ooxExcelShowGridLines === "boolean") options.ooxExcelShowGridLines = args.ooxExcelShowGridLines;
			if (typeof args.ooxExcelEvaluateAutoFilter === "boolean") options.ooxExcelEvaluateAutoFilter = args.ooxExcelEvaluateAutoFilter;
			if (typeof args.ooxExcelEvaluateFormulasOnOpen === "boolean") options.ooxExcelEvaluateFormulasOnOpen = args.ooxExcelEvaluateFormulasOnOpen;
			if (Array.isArray(args.ooxSheetFilter)) {
				options.ooxSheetFilter = args.ooxSheetFilter.map(v => String(v || "").trim()).filter(Boolean);
			} else if (typeof args.ooxSheetFilter === "string" && args.ooxSheetFilter.trim()) {
				options.ooxSheetFilter = args.ooxSheetFilter.split(/[,，]/).map(v => v.trim()).filter(Boolean);
			}
			if (typeof args.ooxIncludeNotesSlides === "boolean") options.ooxIncludeNotesSlides = args.ooxIncludeNotesSlides;
			if (typeof args.revisionMode === "string" && args.revisionMode.trim()) {
				const revisionMode = args.revisionMode.trim().toLowerCase();
				if (!["all", "none", "original", "simple", "final"].includes(revisionMode)) {
					throw new Error(`无效的修订视图模式：${args.revisionMode}`);
				}
				options.revisionMode = revisionMode;
			}
			if (typeof args.showComments === "boolean") options.showComments = args.showComments;
			const supportsPassword = format === "ofd" || format === "pdf" || isOOX;
			const hasOutputPassword = typeof args.outputPassword === "string" && args.outputPassword.length > 0;
			if (hasOutputPassword && !supportsPassword) {
				throw new Error(`目标格式${format.toUpperCase()}不支持口令加密，请移除outputPassword参数`);
			}
			const docEnc = st.doc?.encryption;
			const docFormat = String(st.sourceFormat || st.doc?.format || "").toLowerCase();
			const encMethods = Array.isArray(docEnc?.methods) && docEnc.methods.length ? docEnc.methods : docEnc?.method ? [docEnc.method] : [];
			const canKeepEncryption = Boolean(docEnc?.encrypted && !docEnc?.policyRequired) && (
				format === "ofd" && contentMode === "vector"
					? !docEnc.sourceCertOnly
					: supportsPassword && (
						(encMethods.length === 1 && encMethods[0] === "1.1.1")
						|| (encMethods.length === 1 && encMethods[0] === "1.1.2" && ["docx", "xlsx", "pptx"].includes(docFormat) && isOOX && Boolean(docEnc.sourceCertOnly && docEnc.sourceCertReencrypt))
					)
			);
			if (args.keepPassword === true && !hasOutputPassword && docEnc?.encrypted && !canKeepEncryption) {
				if (docEnc.sourceCertOnly && format === "ofd") {
					throw new Error("当前文档为Office证书加密，导出OFD无法保留原证书加密；请指定outputPassword或将keepPassword设为false以明文导出");
				}
				if (docEnc.sourceCertOnly && isOOX && !docEnc.sourceCertReencrypt) {
					throw new Error(`当前文档缺少可用的RSA证书，导出${format.toUpperCase()}无法保留原证书加密；请指定outputPassword或将keepPassword设为false以明文导出`);
				}
				throw new Error(`当前文档加密方式无法在导出${format.toUpperCase()}时保留原加密；请指定outputPassword或将keepPassword设为false以明文导出`);
			}
			if (hasOutputPassword) options.outputPassword = args.outputPassword;
			if (typeof args.keepPassword === "boolean") options.keepPassword = args.keepPassword && canKeepEncryption;
			if (Number.isFinite(Number(args.dpi)) && Number(args.dpi) > 0) options.dpi = Number(args.dpi);
			if (Number.isFinite(Number(args.fallbackRasterDPI)) && Number(args.fallbackRasterDPI) > 0) options.fallbackRasterDPI = Number(args.fallbackRasterDPI);
			const exported = await ctx.exportDocument(format, indices, options);
			if (!exported?.ok) {
				if (exported?.canceled) {
					return { detail: "已取消", result: { ok: false, canceled: true, format, compression: compressionPreset, ...(isOOX ? { ooxLayout } : {}), ...(isHTML ? { htmlMode } : {}) } };
				}
				throw new Error(exported?.error || "导出失败");
			}
			const effectiveKeepPassword = !hasOutputPassword && options.keepPassword === true && canKeepEncryption;
			const preservedOFDEncryption = format === "ofd" && args.keepPassword !== false && canKeepEncryption && !hasOutputPassword;
			const encryptedOutput = typeof exported.encrypted === "boolean" ? exported.encrypted : (hasOutputPassword || effectiveKeepPassword || preservedOFDEncryption);
			const parts = [format.toUpperCase()];
			if (contentMode !== "vector") parts.push({ image: "纯图", gray: "灰度", mono: "黑白" }[contentMode]);
			if (encryptedOutput) parts.push("加密");
			const pageCount = indices ? indices.length : (st.doc?.pageCount || 0);
			if (indices && indices.length === 1) parts.push(`第${indices[0] + 1}页`);
			else if (pageCount > 0) parts.push(`共${pageCount}页`);
			return {
				detail: parts.join("、"),
				result: {
					ok: true,
					format,
					...(contentMode !== "vector" ? { contentMode } : {}),
					compression: compressionPreset,
					...(isOOX ? { ooxLayout, ooxPreserveVectors: options.ooxPreserveVectors, ...(options.ooxEmbedFonts ? { ooxEmbedFonts: true } : {}) } : {}),
					...(isHTML ? { htmlMode, ...(options.htmlTitle ? { htmlTitle: options.htmlTitle } : {}), ...(options.htmlLang ? { htmlLang: options.htmlLang } : {}), ...(typeof options.includeOutline === "boolean" ? { includeOutline: options.includeOutline } : {}), ...(typeof options.includeNotes === "boolean" ? { includeNotes: options.includeNotes } : {}), ...(typeof options.interactiveAnimations === "boolean" ? { interactiveAnimations: options.interactiveAnimations } : {}), ...(options.htmlAutoPlayMs !== undefined ? { htmlAutoPlayMs: options.htmlAutoPlayMs } : {}), ...(typeof options.htmlTextAsPath === "boolean" ? { htmlTextAsPath: options.htmlTextAsPath } : {}), ...(typeof options.htmlEmbed === "boolean" ? { htmlEmbed: options.htmlEmbed } : {}) } : {}),
					...(typeof options.skipHiddenSlides === "boolean" ? { skipHiddenSlides: options.skipHiddenSlides } : {}),
					...(options.ooxExcelFitToWidth !== undefined ? { ooxExcelFitToWidth: options.ooxExcelFitToWidth } : {}),
					...(typeof options.ooxExcelAutoLandscape === "boolean" ? { ooxExcelAutoLandscape: options.ooxExcelAutoLandscape } : {}),
					...(typeof options.ooxExcelShowGridLines === "boolean" ? { ooxExcelShowGridLines: options.ooxExcelShowGridLines } : {}),
					...(typeof options.ooxExcelEvaluateAutoFilter === "boolean" ? { ooxExcelEvaluateAutoFilter: options.ooxExcelEvaluateAutoFilter } : {}),
					...(typeof options.ooxExcelEvaluateFormulasOnOpen === "boolean" ? { ooxExcelEvaluateFormulasOnOpen: options.ooxExcelEvaluateFormulasOnOpen } : {}),
					...(Array.isArray(options.ooxSheetFilter) ? { ooxSheetFilter: options.ooxSheetFilter } : {}),
					...(typeof options.ooxIncludeNotesSlides === "boolean" ? { ooxIncludeNotesSlides: options.ooxIncludeNotesSlides } : {}),
					...(options.revisionMode ? { revisionMode: options.revisionMode } : {}),
					...(typeof options.showComments === "boolean" ? { showComments: options.showComments } : {}),
					...(hasOutputPassword ? { outputPasswordProtected: true } : {}),
					...(typeof args.keepPassword === "boolean" ? { keepPassword: effectiveKeepPassword } : {}),
					encrypted: encryptedOutput,
					...(indices ? { pages: indices.map(i => i + 1) } : {}),
				},
			};
		},
	},
	{
		name: "inspect_office_source",
		label: () => "详查原档",
		description: "只读检查当前未编辑外部Office文档（DOCX/XLSX/PPTX及其宏/模板变体）的原生结构、变体/模板/宏标记、敏感度标签与导入签名：XLSX返回工作表列表/起始页码(1基)/页数/维度/指定区域单元格公式与原始值；DOCX返回修订与批注回复；PPTX返回幻灯片尺寸/分节/自定义放映/隐藏页/每页切换(含Morph)/动画步进/音视频媒体/备注与批注。",
		parameters: {
			type: "object",
			properties: {
				sheet: { type: "string", description: "XLSX指定工作表名称（可选）" },
				sheetIndex: { type: "integer", description: "XLSX指定工作表序号，从1开始（可选）" },
				range: { type: "string", description: "XLSX单元格区域如A1:F20或单格B2（可选）" },
				includeCells: { type: "boolean", description: "XLSX未指定工作表/区域时是否返回首表单元格（可选）" },
				maxCells: { type: "integer", description: "XLSX最多返回单元格数量，默认200，上限1000（可选）" },
				revisionOffset: { type: "integer", description: "DOCX修订列表起始偏移，从0开始（可选）" },
				revisionLimit: { type: "integer", description: "DOCX修订列表最多返回条数，0或省略返回全部（可选）" },
				slide: { type: "integer", description: "PPTX指定幻灯片页码，从1开始，省略返回全部页（可选）" },
			},
		},
		async run(ctx, args) {
			const st = ctx.requireDoc();
			if (st.editing) throw new Error("当前处于编辑状态，仅支持只读检查未编辑的外部Office源文档");
			const fmt = String(st.sourceFormat || st.doc?.format || "").toLowerCase();
			if (!["docx", "xlsx", "pptx"].includes(fmt)) {
				throw new Error("当前文档不是外部Office文档（DOCX/XLSX/PPTX）");
			}
			const req = {};
			if (typeof args.sheet === "string" && args.sheet.trim()) req.sheet = args.sheet.trim();
			if (args.sheetIndex !== undefined && args.sheetIndex !== null) {
				const idx = Number(args.sheetIndex);
				if (!Number.isInteger(idx) || idx < 1) throw new Error(`无效的工作表序号：${args.sheetIndex}`);
				req.sheetIndex = idx - 1;
			}
			if (typeof args.range === "string" && args.range.trim()) req.range = args.range.trim();
			if (typeof args.includeCells === "boolean") req.includeCells = args.includeCells;
			if (args.maxCells !== undefined && args.maxCells !== null) {
				const cap = Number(args.maxCells);
				if (!Number.isInteger(cap) || cap < 1 || cap > 1000) throw new Error(`无效的单元格上限：${args.maxCells}`);
				req.maxCells = cap;
			}
			if (args.revisionOffset !== undefined && args.revisionOffset !== null) {
				const off = Number(args.revisionOffset);
				if (!Number.isInteger(off) || off < 0) throw new Error(`无效的修订偏移：${args.revisionOffset}`);
				req.revisionOffset = off;
			}
			if (args.revisionLimit !== undefined && args.revisionLimit !== null) {
				const lim = Number(args.revisionLimit);
				if (!Number.isInteger(lim) || lim < 0) throw new Error(`无效的修订条数上限：${args.revisionLimit}`);
				req.revisionLimit = lim;
			}
			if (args.slide !== undefined && args.slide !== null) {
				const sl = Number(args.slide);
				if (!Number.isInteger(sl) || sl < 1) throw new Error(`无效的幻灯片页码：${args.slide}`);
				req.slide = sl;
			}
			const res = await ctx.callWASM("ofdgoInspectOfficeSource", req);
			if (res && Array.isArray(res.sheets)) {
				res.sheets = res.sheets.map(sh => {
					if (!sh || typeof sh !== "object") return sh;
					const mapped = { ...sh };
					if (typeof mapped.index === "number") mapped.index += 1;
					if (typeof mapped.startPage === "number" && mapped.startPage >= 0) mapped.startPage += 1;
					return mapped;
				});
			}
			let detail = String(res?.variant || res?.format || fmt).toUpperCase();
			if (res?.format === "xlsx") detail = `共${res.sheetCount || 0}表`;
			else if (res?.format === "docx") {
				const rev = res.revisionCount || 0;
				const cmt = res.commentCount || 0;
				if (rev && cmt) detail = `修订${rev}处、批注${cmt}条`;
				else if (rev) detail = `修订${rev}处`;
				else if (cmt) detail = `批注${cmt}条`;
				else detail = "无修订";
			} else if (res?.format === "pptx") detail = `共${res.slideCount || 0}页`;
			return { detail, result: res };
		},
	},
	{
		name: "merge_documents",
		label: () => "合并文档",
		description: "将当前已打开的多个文档标签（支持OFD/PDF/XPS/Office混排）合并为一个OFD、PDF、XPS、OXPS或多页TIFF/JB2/JXR，支持偶页补白、连续页码、纸张规格、多卷保签及新标签打开。",
		parameters: {
			type: "object",
			properties: {
				tabIds: { type: "array", items: { type: "integer" }, description: "可选要合并的已打开标签ID列表（见[当前状态]其他已开标签，省略合并全部已打开标签）" },
				format: { type: "string", enum: ["ofd", "pdf", "xps", "oxps", "tiff", "jb2", "jxr"], description: "输出格式，默认ofd" },
				structure: { type: "string", enum: ["single", "multi"], description: "OFD输出结构：single单卷、multi多卷（每文件独立子文档，OFD源保签），默认single" },
				outlineMode: { type: "string", enum: ["filename", "keep", "none"], description: "目录策略：filename按文件名生成、keep保留源目录、none关闭，默认filename" },
				paper: { type: "string", enum: ["keep", "a4", "a3", "a5"], description: "纸张规格：keep原样、a4、a3、a5，默认keep" },
				padEvenPages: { type: "boolean", description: "单文件奇数页时是否自动补白便于双面打印" },
				continuousPageNumbers: { type: "boolean", description: "是否在合并后统一添加连续页码" },
				outputPassword: { type: "string", description: "可选输出口令（支持OFD/PDF）" },
				openInTab: { type: "boolean", description: "合并为文档格式时是否直接在新标签页打开，默认true" },
			},
		},
		async run(ctx, args) {
			const format = String(args.format || "ofd").trim().toLowerCase();
			if (!["ofd", "pdf", "xps", "oxps", "tiff", "jb2", "jxr"].includes(format)) throw new Error(`不支持的目标格式：${format}`);
			const structure = String(args.structure || "single").trim().toLowerCase();
			if (!["single", "multi"].includes(structure)) throw new Error(`无效的合并结构：${structure}`);
			if (structure === "multi" && format !== "ofd") throw new Error("多卷合并结构仅支持OFD输出格式");
			const outlineMode = String(args.outlineMode || "filename").trim().toLowerCase();
			if (!["filename", "keep", "none"].includes(outlineMode)) throw new Error(`无效的目录策略：${outlineMode}`);
			const paper = String(args.paper || "keep").trim().toLowerCase();
			if (!["keep", "a4", "a3", "a5"].includes(paper)) throw new Error(`无效的纸张规格：${paper}`);
			const outPwd = typeof args.outputPassword === "string" ? args.outputPassword : "";
			if (outPwd && format !== "ofd" && format !== "pdf") throw new Error(`目标格式${format.toUpperCase()}不支持口令加密`);
			const reqTabIds = Array.isArray(args.tabIds) && args.tabIds.length ? args.tabIds : null;
			if (reqTabIds) {
				for (const raw of reqTabIds) {
					const id = Number(raw);
					if (!Number.isInteger(id) || id < 1) throw new Error(`标签ID无效：${raw}`);
				}
			}
			let inputTempDir = null;
			let outTempDir = null;
			try {
				if (ctx.createTempDirectory) inputTempDir = await ctx.createTempDirectory();
				const tabs = await ctx.getAllOpenDocumentFiles({
					...(reqTabIds ? { tabIds: reqTabIds } : {}),
					...(outPwd ? { allowDecryptedSnapshot: true } : { confirmDecrypt: true }),
					...(inputTempDir ? { tempDir: inputTempDir } : {}),
				});
				if (!tabs.length) throw new Error("未打开文档");
				let selected = tabs;
				if (reqTabIds) {
					selected = [];
					const byId = new Map(tabs.map(t => [t.id, t]));
					for (const raw of reqTabIds) {
						const hit = byId.get(Number(raw));
						if (!hit) throw new Error(`目标标签不存在或已关闭：#${raw}`);
						selected.push(hit);
					}
				}
				const items = selected.map(t => ({
					name: t.name,
					input: t.file,
					...(Number(t.documentIndex) > 0 ? { documentIndex: Math.trunc(Number(t.documentIndex)) } : {}),
				}));
				const baseName = String(selected[0].name || "合并文档").replace(/\.[^.]+$/, "");
				if (ctx.createTempDirectory) outTempDir = await ctx.createTempDirectory();
				const pwdBytes = outPwd ? new TextEncoder().encode(outPwd) : null;
				let res;
				try {
					res = await ctx.callTool("ofdgoToolMerge", [items, {
						name: `${baseName}_合并`,
						format,
						structure,
						outlineMode,
						paper: { preset: paper },
						padEvenPages: Boolean(args.padEvenPages),
						continuousPageNumbers: Boolean(args.continuousPageNumbers),
						...(pwdBytes ? { outputPassword: pwdBytes } : {}),
						...(outTempDir ? { outputDirHandle: outTempDir } : {}),
						allowDecrypted: true,
					}]);
				} finally {
					pwdBytes?.fill(0);
				}
				const fileName = `${baseName}_合并.${res?.extension || format}`;
				const wantOpen = outPwd ? args.openInTab === true : args.openInTab !== false;
				const openInTab = wantOpen && ["ofd", "pdf", "xps", "oxps"].includes(res?.format || format);
				if (res?.streamedToDisk && outTempDir) {
					const outFile = await readStreamedToolFile(outTempDir, res, fileName);
					if (!outFile?.size) throw new Error("合并输出为空");
					if (openInTab) {
						const dir = outTempDir;
						await ctx.openFileInTab(outFile, fileName, { foreground: Boolean(outPwd), tempDir: dir, onHandOff: () => { outTempDir = null; } });
						outTempDir = null;
					} else {
						await ctx.downloadFile(outFile, res.mime, fileName);
					}
				} else {
					if (!res?.bytes?.byteLength) throw new Error("合并输出为空");
					if (openInTab) await ctx.openBytesInTab(res.bytes, res.mime, fileName, { foreground: Boolean(outPwd) });
					else await ctx.downloadBytes(res.bytes, res.mime, fileName);
				}
				const outFmt = String(res.format || format).toUpperCase();
				const detailParts = [outFmt];
				if (res.documents > 1) detailParts.push(`${res.documents}卷`);
				if (outPwd) detailParts.push("加密");
				detailParts.push(`共${res.pages || 0}页`);
				return {
					detail: detailParts.join("、"),
					result: { ok: true, format: res.format || format, documents: res.documents || 1, pages: res.pages || 0, sources: selected.map(t => t.name), fileName, openedInTab: openInTab },
				};
			} finally {
				if (inputTempDir) await ctx.removeTempDirectory?.(inputTempDir).catch(() => {});
				if (outTempDir) await ctx.removeTempDirectory?.(outTempDir).catch(() => {});
			}
		},
	},
	{
		name: "split_document",
		label: a => a?.planOnly ? "预览拆分" : "拆分文档",
		description: "将当前文档按页码范围、每N页、均分N份、目录章节、体积上限、奇偶页、画幅切片（左右/上下中切、四宫/九宫、A4/A3）或多卷拆包进行拆分，支持先预览方案或直接打包下载。",
		parameters: {
			type: "object",
			properties: {
				mode: { type: "string", enum: ["ranges", "pages", "parts", "outline", "size", "parity", "tile", "docs"], description: "拆分方式，默认pages" },
				format: { type: "string", enum: ["same", "ofd", "pdf", "xps", "oxps", "png", "jpg", "bmp", "tiff", "jb2", "jp2", "jxl", "jxr"], description: "输出格式，默认same随源" },
				rangeExpr: { type: "string", description: "mode=ranges时的页段表达式，用分号分隔如1-3;4-6;7" },
				pageCount: { type: "integer", description: "mode=pages时每份页数，默认1" },
				partCount: { type: "integer", description: "mode=parts时均分份数，默认2" },
				outlineLevel: { type: "integer", description: "mode=outline时按第几级目录拆（1-3），默认1" },
				maxMB: { type: "number", description: "mode=size时单份体积上限MB，默认10" },
				tilePreset: { type: "string", enum: ["2x1", "1x2", "2x2", "3x3", "a4", "a3"], description: "mode=tile时切片规格，默认2x1" },
				naming: { type: "string", description: "命名模板，如{名称}_{序号}或{名称}_{标题}" },
				planOnly: { type: "boolean", description: "为true时仅返回拆分预览清单不生成下载" },
			},
		},
		async run(ctx, args) {
			const st = ctx.requireDoc();
			const mode = String(args.mode || "pages").trim().toLowerCase();
			if (!["ranges", "pages", "parts", "outline", "size", "parity", "tile", "docs"].includes(mode)) throw new Error(`无效的拆分方式：${mode}`);
			const format = String(args.format || "same").trim().toLowerCase();
			if (!["same", "ofd", "pdf", "xps", "oxps", "png", "jpg", "bmp", "tiff", "jb2", "jp2", "jxl", "jxr"].includes(format)) throw new Error(`不支持的目标格式：${format}`);
			const tilePreset = String(args.tilePreset || "2x1").trim().toLowerCase();
			if (mode === "tile" && !["2x1", "1x2", "2x2", "3x3", "a4", "a3"].includes(tilePreset)) throw new Error(`无效的切片规格：${tilePreset}`);
			const planOnly = Boolean(args.planOnly);
			let tempDir = null;
			try {
				if (ctx.createTempDirectory) tempDir = await ctx.createTempDirectory();
				const file = await ctx.getTabDocumentFile({
					...(planOnly ? { allowDecryptedSnapshot: true } : { confirmDecrypt: true }),
					...(tempDir ? { tempDir } : {}),
				});
				if (!file) throw new Error("未打开文档");
				const rawPageCount = Number(args.pageCount);
				const pageCount = Number.isFinite(rawPageCount) && rawPageCount > 0 ? Math.max(1, Math.trunc(rawPageCount)) : 1;
				const rawPartCount = Number(args.partCount);
				const partCount = Number.isFinite(rawPartCount) && rawPartCount > 0 ? Math.max(1, Math.trunc(rawPartCount)) : 2;
				const rawOutlineLevel = Number(args.outlineLevel);
				const outlineLevel = Number.isFinite(rawOutlineLevel) && rawOutlineLevel > 0 ? Math.min(3, Math.max(1, Math.trunc(rawOutlineLevel))) : 1;
				const rawMaxMB = Number(args.maxMB);
				const maxMB = Number.isFinite(rawMaxMB) && rawMaxMB > 0 ? rawMaxMB : 10;
				const docIndex = Number.isInteger(Number(st.doc?.documentIndex)) && Number(st.doc?.documentIndex) > 0 ? Number(st.doc.documentIndex) : 0;
				const res = await ctx.callTool("ofdgoToolSplit", [file, {
					mode,
					name: file.name,
					format,
					rangeExpr: typeof args.rangeExpr === "string" ? args.rangeExpr : "",
					pageCount,
					partCount,
					outlineLevel,
					maxMB,
					tilePreset,
					naming: typeof args.naming === "string" && args.naming.trim() ? args.naming.trim() : "{名称}_{序号}",
					...(docIndex > 0 ? { documentIndex: docIndex } : {}),
					planOnly,
					archive: !planOnly,
					...(!planOnly && tempDir ? { outputDirHandle: tempDir } : {}),
					allowDecrypted: true,
				}]);
				if (planOnly) {
					const rawPlans = Array.isArray(res?.plans) ? res.plans : [];
					const plans = rawPlans.map(plan => {
						if (!plan || typeof plan !== "object") return plan;
						const mapped = { ...plan };
						if (Number.isInteger(mapped.index)) mapped.index += 1;
						if (Number.isInteger(mapped.documentIndex)) mapped.documentIndex += 1;
						if (Array.isArray(mapped.pages)) mapped.pages = mapped.pages.map(p => Number.isInteger(p) ? p + 1 : p);
						return mapped;
					});
					return { detail: `共${plans.length}份`, result: { ok: true, mode, count: plans.length, plans } };
				}
				const baseName = String(file.name || "文档").replace(/\.[^.]+$/, "");
				const zipName = `${baseName}_拆分.zip`;
				if (res?.streamedToDisk && tempDir) {
					const outFile = await readStreamedToolFile(tempDir, res, zipName);
					if (!outFile?.size) throw new Error("未生成可保存的拆分文件");
					await ctx.downloadFile(outFile, "application/zip", zipName);
				} else {
					if (!res?.bytes?.byteLength) throw new Error("未生成可保存的拆分文件");
					await ctx.downloadBytes(res.bytes, "application/zip", zipName);
				}
				return { detail: `共${res?.count || 0}份`, result: { ok: true, mode, count: res?.count || 0, fileName: zipName } };
			} finally {
				if (tempDir) await ctx.removeTempDirectory?.(tempDir).catch(() => {});
			}
		},
	},
	{
		name: "stitch_pages",
		label: () => "拼接页面",
		description: "将当前文档全部或指定页拼合为竖拼/横拼长图或M×N宫格拼版（N-Up），支持裁切线、纸张尺寸、OFD/PDF矢量及PNG/JPG/BMP/TIFF/JB2/JP2/JXL/JXR输出。",
		parameters: {
			type: "object",
			properties: {
				pages: { type: "string", description: "可选页码范围如1-4,6，留空为全部页" },
				layout: { type: "string", enum: ["vertical", "horizontal", "grid"], description: "拼版方式：vertical竖拼、horizontal横拼、grid宫格，默认grid" },
				columns: { type: "integer", description: "layout=grid时的列数，默认2" },
				rows: { type: "integer", description: "layout=grid时的行数，默认2" },
				cutLine: { type: "string", enum: ["none", "dashed", "border"], description: "裁线样式：none关闭、dashed虚线、border边框，默认dashed" },
				paper: { type: "string", enum: ["image", "a4", "a3", "a5"], description: "纸张规格：image随图、a4、a3、a5，默认a4" },
				format: { type: "string", enum: ["ofd", "pdf", "png", "jpg", "bmp", "tiff", "jb2", "jp2", "jxl", "jxr"], description: "输出格式，默认ofd" },
				dpi: { type: "number", description: "光栅DPI，默认300" },
				openInTab: { type: "boolean", description: "输出为OFD或PDF时是否直接在新标签页打开" },
			},
		},
		async run(ctx, args) {
			const st = ctx.requireDoc();
			const layout = String(args.layout || "grid").trim().toLowerCase();
			if (!["vertical", "horizontal", "grid"].includes(layout)) throw new Error(`无效的拼版方式：${layout}`);
			const format = String(args.format || "ofd").trim().toLowerCase();
			if (!["ofd", "pdf", "png", "jpg", "bmp", "tiff", "jb2", "jp2", "jxl", "jxr"].includes(format)) throw new Error(`不支持的目标格式：${format}`);
			const paper = String(args.paper || "a4").trim().toLowerCase();
			if (!["image", "a4", "a3", "a5"].includes(paper)) throw new Error(`无效的纸张规格：${paper}`);
			const cutLine = String(args.cutLine || "dashed").trim().toLowerCase();
			if (!["none", "dashed", "border"].includes(cutLine)) throw new Error(`无效的裁线样式：${cutLine}`);
			const cols = args.columns !== undefined ? Number(args.columns) : 2;
			const rows = args.rows !== undefined ? Number(args.rows) : 2;
			if (!Number.isFinite(cols) || !Number.isInteger(cols) || cols <= 0 || cols > 24 || !Number.isFinite(rows) || !Number.isInteger(rows) || rows <= 0 || rows > 24) throw new Error("行列数须为1至24的整数");
			let inputTempDir = null;
			let outTempDir = null;
			try {
				if (ctx.createTempDirectory) inputTempDir = await ctx.createTempDirectory();
				const file = await ctx.getTabDocumentFile({ confirmDecrypt: true, ...(inputTempDir ? { tempDir: inputTempDir } : {}) });
				if (!file) throw new Error("未打开文档");
				const rawDPI = Number(args.dpi);
				const dpi = Number.isFinite(rawDPI) && rawDPI > 0 ? rawDPI : 300;
				const docIndex = Number.isInteger(Number(st.doc?.documentIndex)) && Number(st.doc?.documentIndex) > 0 ? Number(st.doc.documentIndex) : 0;
				const baseName = String(file.name || "拼图").replace(/\.[^.]+$/, "");
				if (ctx.createTempDirectory) outTempDir = await ctx.createTempDirectory();
				const res = await ctx.callTool("ofdgoToolStitch", [[{
					name: file.name,
					input: file,
					...(docIndex > 0 ? { documentIndex: docIndex } : {}),
					pageRange: typeof args.pages === "string" ? args.pages.trim() : "",
				}], {
					name: baseName,
					layout,
					format,
					columns: cols,
					rows,
					cutLine,
					dpi,
					paper: { preset: paper },
					...(outTempDir ? { archive: true, outputDirHandle: outTempDir } : {}),
					allowDecrypted: true,
				}]);
				const outName = `${baseName}_拼图.${res?.extension || format}`;
				const openInTab = Boolean(args.openInTab) && !res?.archive && ["ofd", "pdf"].includes(res?.format || format);
				if (res?.streamedToDisk && outTempDir) {
					const outFile = await readStreamedToolFile(outTempDir, res, outName);
					if (!outFile?.size) throw new Error("拼图输出为空");
					if (openInTab) {
						const dir = outTempDir;
						await ctx.openFileInTab(outFile, outName, { tempDir: dir, onHandOff: () => { outTempDir = null; } });
						outTempDir = null;
					} else {
						await ctx.downloadFile(outFile, res.mime, outName);
					}
				} else {
					if (!res?.bytes?.byteLength) throw new Error("拼图输出为空");
					if (openInTab) await ctx.openBytesInTab(res.bytes, res.mime, outName);
					else await ctx.downloadBytes(res.bytes, res.mime, outName);
				}
				return {
					detail: `${String(res.format || format).toUpperCase()}、共${res.pages || 1}页`,
					result: { ok: true, layout, format: res.format || format, archive: Boolean(res.archive), pages: res.pages || 1, fileName: outName, openedInTab: openInTab },
				};
			} finally {
				if (inputTempDir) await ctx.removeTempDirectory?.(inputTempDir).catch(() => {});
				if (outTempDir) await ctx.removeTempDirectory?.(outTempDir).catch(() => {});
			}
		},
	},
	{
		name: "extract_images",
		label: a => a?.mode === "pages" ? "导出图片" : (a?.inspectOnly ? "扫描图片" : "提取图片"),
		description: "从当前文档无损扫描/提取全部内嵌原始图片（支持去重、最小边长过滤与格式转码），或将指定页面批量渲染出图为PNG/JPG/BMP/TIFF/JB2/JP2/JXL/JXR/SVG并打包下载。",
		parameters: {
			type: "object",
			properties: {
				mode: { type: "string", enum: ["embedded", "pages"], description: "embedded提取内嵌原图、pages页面出图，默认embedded" },
				inspectOnly: { type: "boolean", description: "mode=embedded时为true仅扫描原图元数据清单不下载" },
				pages: { type: "string", description: "可选页码范围如1-5，留空为全部页" },
				format: { type: "string", enum: ["raw", "png", "jpg", "bmp", "tiff", "jb2", "jp2", "jxl", "jxr", "svg"], description: "输出格式：原图模式支持raw(默认)及各光栅格式，出图模式支持png(默认)/jpg/bmp/tiff/jb2/jp2/jxl/jxr/svg" },
				deduplicate: { type: "boolean", description: "原图模式是否自动去重，默认true" },
				minPx: { type: "integer", description: "原图模式过滤小于该像素边长的小图，默认0不过滤" },
				dpi: { type: "number", description: "出图模式渲染DPI，默认300" },
				colorMode: { type: "string", enum: ["color", "gray", "mono", "alpha"], description: "出图色彩模式：color原色、gray灰度、mono黑白、alpha透明，默认color" },
			},
		},
		async run(ctx, args) {
			const st = ctx.requireDoc();
			const mode = String(args.mode || "embedded").trim().toLowerCase();
			if (!["embedded", "pages"].includes(mode)) throw new Error(`无效的提图模式：${mode}`);
			const inspectOnly = mode === "embedded" && Boolean(args.inspectOnly);
			const format = String(args.format || (mode === "embedded" ? "raw" : "png")).trim().toLowerCase();
			const allowedFormats = mode === "embedded"
				? ["raw", "png", "jpg", "bmp", "tiff", "jb2", "jp2", "jxl", "jxr"]
				: ["png", "jpg", "bmp", "tiff", "jb2", "jp2", "jxl", "jxr", "svg"];
			if (!allowedFormats.includes(format)) throw new Error(`不支持的目标格式：${format}`);
			const rawColorMode = String(args.colorMode || "color").trim().toLowerCase();
			if (!["color", "gray", "mono", "alpha"].includes(rawColorMode)) throw new Error(`无效的色彩模式：${rawColorMode}`);
			let tempDir = null;
			try {
				if (ctx.createTempDirectory) tempDir = await ctx.createTempDirectory();
				const file = await ctx.getTabDocumentFile({
					...(inspectOnly ? { allowDecryptedSnapshot: true } : { confirmDecrypt: true }),
					...(tempDir ? { tempDir } : {}),
				});
				if (!file) throw new Error("未打开文档");
				const colorMode = format === "jb2" ? "mono" : ((format === "jpg" || format === "bmp") && rawColorMode === "alpha" ? "color" : rawColorMode);
				const rawMinPx = Number(args.minPx);
				const minPx = Number.isFinite(rawMinPx) && rawMinPx > 0 ? Math.trunc(rawMinPx) : 0;
				const rawDPI = Number(args.dpi);
				const dpi = Number.isFinite(rawDPI) && rawDPI > 0 ? rawDPI : 300;
				const docIndex = Number.isInteger(Number(st.doc?.documentIndex)) && Number(st.doc?.documentIndex) > 0 ? Number(st.doc.documentIndex) : 0;
				const res = await ctx.callTool("ofdgoToolExtract", [file, {
					mode,
					inspectOnly,
					name: file.name,
					format,
					pageRange: typeof args.pages === "string" ? args.pages.trim() : "",
					deduplicate: args.deduplicate !== false,
					minPx,
					dpi,
					colorMode,
					...(docIndex > 0 ? { documentIndex: docIndex } : {}),
					archive: !inspectOnly,
					...(!inspectOnly && tempDir ? { outputDirHandle: tempDir } : {}),
					...(!inspectOnly ? { allowDecrypted: true } : {}),
				}]);
				if (inspectOnly) {
					const images = (Array.isArray(res?.images) ? res.images : []).map(it => ({
						id: it.id,
						name: it.name,
						format: it.format,
						width: it.width,
						height: it.height,
						bytes: it.bytes,
						pages: it.pages,
						occurrences: it.occurrences,
					}));
					return { detail: `共${images.length}张`, result: { ok: true, mode, count: images.length, images } };
				}
				const count = Number(res?.count) || 0;
				const baseName = String(file.name || "图片").replace(/\.[^.]+$/, "");
				const zipName = `${baseName}_${mode === "embedded" ? "原图" : "出图"}.zip`;
				if (count > 0) {
					if (res?.streamedToDisk && tempDir) {
						const outFile = await readStreamedToolFile(tempDir, res, zipName);
						if (!outFile?.size) throw new Error("提取图片输出为空");
						await ctx.downloadFile(outFile, "application/zip", zipName);
					} else {
						if (!res?.bytes?.byteLength) throw new Error("提取图片输出为空");
						await ctx.downloadBytes(res.bytes, "application/zip", zipName);
					}
				}
				return { detail: `共${count}张`, result: { ok: true, mode, count, ...(count > 0 ? { fileName: zipName } : {}) } };
			} finally {
				if (tempDir) await ctx.removeTempDirectory?.(tempDir).catch(() => {});
			}
		},
	},
	{
		name: "copy_from_tab",
		label: a => ({ pages: "复制页面", objects: "复制对象", image: "复制图片", attachment: "复制附件" }[a?.mode] || "复制内容"),
		description: "只读复制其他已开标签的整页、对象（文字+嵌入字体、矢量+渐变、表格、条码、组合与批注）、图片资源或附件并写入当前文档（自动进入撤销栈，不改动来源标签）。",
		parameters: {
			type: "object",
			properties: {
				sourceTabId: { type: "integer", description: "来源标签ID（见[当前状态]其他已开标签）" },
				mode: { type: "string", enum: ["pages", "objects", "image", "attachment"], description: "复制模式：pages整页、objects指定对象、image图片资源、attachment附件" },
				pages: { type: "string", description: "mode=pages时的来源页码范围如1,3-5，留空复制全部页" },
				position: { type: "integer", description: "mode=pages时的1基插入页码位置，省略则追加到末尾" },
				outlines: { type: "boolean", description: "mode=pages时是否同步导入目录大纲，默认false" },
				sourcePage: { type: "integer", description: "mode=objects或image(按objectID)时的来源页码（1基），默认1" },
				objectIDs: { type: "array", items: { type: "string" }, description: "mode=objects时要复制的来源页对象ID列表（可从list_page_objects获得）" },
				targetPage: { type: "integer", description: "mode=objects或image时的目标页码（1基），默认当前页" },
				x: { type: "number", description: "mode=objects可选目标左上角X坐标mm，或mode=image插入X坐标mm" },
				y: { type: "number", description: "mode=objects可选目标左上角Y坐标mm，或mode=image插入Y坐标mm" },
				dx: { type: "number", description: "mode=objects未传x/y时的横向偏移mm，默认0" },
				dy: { type: "number", description: "mode=objects未传x/y时的纵向偏移mm，默认0" },
				resourceID: { type: "string", description: "mode=image时的来源图片资源ID（可从get_document_info或list_page_objects获得）" },
				objectID: { type: "string", description: "mode=image时的来源图片/模板图/签章对象ID" },
				width: { type: "number", description: "mode=image时的目标宽度mm，默认80" },
				attachmentID: { type: "string", description: "mode=attachment时的来源附件ID（可从get_document_info获得）" },
				name: { type: "string", description: "mode=attachment时可选重命名，留空沿用原名" },
			},
			required: ["sourceTabId", "mode"],
		},
		async run(ctx, args) {
			const srcTabId = Number(args.sourceTabId);
			if (!Number.isInteger(srcTabId) || srcTabId < 1) throw new Error(`无效的来源标签ID：${args.sourceTabId}`);
			const mode = String(args.mode || "").trim().toLowerCase();
			if (!["pages", "objects", "image", "attachment"].includes(mode)) throw new Error(`无效的复制模式：${args.mode}`);
			if (mode === "pages") {
				let tempDir = null;
				try {
					if (ctx.createTempDirectory) tempDir = await ctx.createTempDirectory();
					const prepared = await ctx.withSourceTab(srcTabId, async sourceCtx => {
						const srcSt = sourceCtx.requireDoc();
						const rawRange = String(args.pages || "").trim();
						let pageIndices = null;
						if (rawRange) {
							pageIndices = await sourceCtx.callWASM("ofdgoParsePageRange", rawRange);
							if (!Array.isArray(pageIndices) || !pageIndices.length) throw new Error("页码范围无效");
						} else {
							pageIndices = Array.from({ length: srcSt.doc.pageCount }, (_, i) => i);
						}
						const file = await sourceCtx.getTabDocumentFile({ confirmDecrypt: true, ...(tempDir ? { tempDir } : {}) });
						if (!file) throw new Error("来源标签文档不可用");
						const docIndex = Number.isInteger(Number(srcSt.doc?.documentIndex)) && Number(srcSt.doc?.documentIndex) > 0 ? Number(srcSt.doc.documentIndex) : 0;
						return { file, pageIndices, docIndex, sourceName: sourceCtx.tabName };
					});
					const hadDoc = Boolean(ctx.getState().doc);
					if (!hadDoc) await ctx.createBlankDocument("", 210, 297);
					await ctx.ensureEditing();
					const dstSt = ctx.getState();
					const totalBefore = dstSt.doc?.pageCount || 0;
					const insertAt = !hadDoc
						? 0
						: (Number(args.position) > 0 ? Math.max(0, Math.min(totalBefore, Math.trunc(Number(args.position)) - 1)) : totalBefore);
					const ok = await ctx.changeDocument("ofdgoImportPagesFromInput", prepared.file, prepared.pageIndices, insertAt, {
						...(prepared.docIndex > 0 ? { documentIndex: prepared.docIndex } : {}),
						outlines: Boolean(args.outlines),
						allowDecrypted: true,
					});
					if (!ok) throw new Error("复制页面失败");
					if (!hadDoc && ctx.getState().doc?.pageCount > prepared.pageIndices.length) {
						await ctx.changeDocument("ofdgoChangePage", "delete", ctx.getState().doc.pageCount - 1).catch(() => {});
					}
					const targetPageIdx = Math.max(0, Math.min((ctx.getState().doc?.pageCount || 1) - 1, insertAt));
					await ctx.navigatePage(targetPageIdx);
					return {
						detail: `标签${srcTabId}、共${prepared.pageIndices.length}页`,
						result: { ok: true, mode, sourceTabId: srcTabId, sourceName: prepared.sourceName, copiedPages: prepared.pageIndices.map(i => i + 1), insertedAt: targetPageIdx + 1, pageCount: ctx.getState().doc?.pageCount || 0 },
					};
				} finally {
					if (tempDir) await ctx.removeTempDirectory?.(tempDir).catch(() => {});
				}
			}
			if (mode === "objects") {
				const rawIDs = Array.isArray(args.objectIDs) ? args.objectIDs.map(v => String(v || "").trim()).filter(Boolean) : [];
				if (!rawIDs.length) throw new Error("请提供要复制的对象ID列表objectIDs");
				const hasX = args.x !== undefined && args.x !== null && args.x !== "" && Number.isFinite(Number(args.x));
				const hasY = args.y !== undefined && args.y !== null && args.y !== "" && Number.isFinite(Number(args.y));
				const hasXY = hasX || hasY;
				const exported = await ctx.withSourceTab(srcTabId, async sourceCtx => {
					const srcSt = sourceCtx.requireDoc();
					await sourceCtx.ensureFullSource();
					const srcPageIdx = clampPage(args.sourcePage, srcSt.doc.pageCount, 1) - 1;
					let originX = 0, originY = 0, hasOrigin = false;
					if (hasXY) {
						const det = await sourceCtx.callWASM("ofdgoObjectDetail", srcPageIdx, rawIDs).catch(() => null);
						const list = Array.isArray(det?.objects) ? det.objects : [];
						let minX = Infinity, minY = Infinity;
						for (const o of list) {
							if (Number.isFinite(Number(o?.x)) && Number.isFinite(Number(o?.y))) {
								if (Number(o.x) < minX) minX = Number(o.x);
								if (Number(o.y) < minY) minY = Number(o.y);
							}
						}
						if (Number.isFinite(minX) && Number.isFinite(minY)) {
							originX = minX;
							originY = minY;
							hasOrigin = true;
						}
					}
					const res = await sourceCtx.callWASM("ofdgoExportSelection", srcPageIdx, rawIDs, true);
					const bytes = await readExportedBinaryBytes(res);
					if (!bytes?.length) throw new Error("导出来源对象失败");
					return { bytes, srcPage: srcPageIdx + 1, sourceName: sourceCtx.tabName, originX, originY, hasOrigin };
				});
				if (!ctx.getState().doc) await ctx.createBlankDocument("", 210, 297);
				await ctx.ensureEditing();
				const dstSt = ctx.getState();
				const targetPageIdx = clampPage(args.targetPage, dstSt.doc?.pageCount, dstSt.pageIndex + 1) - 1;
				const hasDX = args.dx !== undefined && args.dx !== null && args.dx !== "" && Number.isFinite(Number(args.dx));
				const hasDY = args.dy !== undefined && args.dy !== null && args.dy !== "" && Number.isFinite(Number(args.dy));
				const dx = hasX && exported.hasOrigin ? Number(args.x) - exported.originX : (hasDX ? Number(args.dx) : 0);
				const dy = hasY && exported.hasOrigin ? Number(args.y) - exported.originY : (hasDY ? Number(args.dy) : 0);
				const ok = await ctx.changeDocument("ofdgoImportObjects", targetPageIdx, exported.bytes, dx, dy);
				if (!ok) throw new Error("导入对象失败");
				const createdIDs = Array.isArray(ctx.getState().lastChangedIDs) ? ctx.getState().lastChangedIDs.slice() : [];
				await ctx.navigatePage(targetPageIdx);
				return {
					detail: `标签${srcTabId}、共${createdIDs.length || rawIDs.length}项`,
					result: { ok: true, mode, sourceTabId: srcTabId, sourceName: exported.sourceName, sourcePage: exported.srcPage, targetPage: targetPageIdx + 1, ids: createdIDs, ...(hasXY && exported.hasOrigin ? { x: roundMM(exported.originX + dx), y: roundMM(exported.originY + dy) } : {}) },
				};
			}
			if (mode === "image") {
				const pulled = await extractCrossTabImageBytes(ctx, srcTabId, { page: args.sourcePage, objectID: args.objectID, resourceID: args.resourceID });
				if (!ctx.getState().doc) await ctx.createBlankDocument("", 210, 297);
				await ctx.ensureEditing();
				const dstSt = ctx.getState();
				const targetPageIdx = clampPage(args.targetPage, dstSt.doc?.pageCount, dstSt.pageIndex + 1) - 1;
				const x = finiteCoord(args.x, 20);
				const y = finiteCoord(args.y, 20);
				const wMM = Number(args.width) > 0 ? Number(args.width) : 80;
				const ok = await ctx.changeDocument("ofdgoInsertImage", targetPageIdx, pulled.bytes, x, y, wMM);
				if (!ok) throw new Error("复制图片失败");
				const createdID = ctx.getState().lastChangedIDs?.[0] || "";
				await ctx.navigatePage(targetPageIdx);
				return {
					detail: `标签${srcTabId}、第${targetPageIdx + 1}页`,
					result: await describeCreatedObject(ctx, targetPageIdx, { mode, sourceTabId: srcTabId, sourceName: pulled.sourceName, ...(pulled.resourceID ? { resourceID: pulled.resourceID } : {}), x: roundMM(x), y: roundMM(y), width: roundMM(wMM) }, createdID),
				};
			}
			const attID = String(args.attachmentID || "").trim();
			if (!attID) throw new Error("请提供来源附件ID attachmentID");
			const pulledAtt = await ctx.withSourceTab(srcTabId, async sourceCtx => {
				const srcSt = sourceCtx.requireDoc();
				const list = Array.isArray(srcSt.doc.attachments) ? srcSt.doc.attachments : [];
				const found = list.find(a => String(a?.id || "") === attID || String(a?.name || "") === attID);
				const realID = found?.id ? String(found.id) : attID;
				const exported = await sourceCtx.callWASM("ofdgoExportAttachment", realID, null);
				const bytes = await readExportedBinaryBytes(exported);
				if (!bytes?.length) throw new Error("未能从来源标签读取指定附件");
				const fileName = String(args.name || "").trim() || found?.name || realID;
				return { bytes, fileName, sourceName: sourceCtx.tabName };
			});
			if (!ctx.getState().doc) await ctx.createBlankDocument("", 210, 297);
			await ctx.ensureEditing();
			const attFile = new File([pulledAtt.bytes], pulledAtt.fileName, { type: "application/octet-stream" });
			const ok = await ctx.changeDocument("ofdgoChangeAttachment", "add", "", [pulledAtt.fileName], [attFile]);
			if (!ok) throw new Error("复制附件失败");
			return {
				detail: `标签${srcTabId}、共1项`,
				result: { ok: true, mode, sourceTabId: srcTabId, sourceName: pulledAtt.sourceName, name: pulledAtt.fileName, bytes: pulledAtt.bytes.byteLength },
			};
		},
	},
];

const CROSS_TAB_TOOL_RULES = {
	get_document_info: { mode: "read" },
	read_pages_text: { mode: "read" },
	search_text: { mode: "read" },
	list_page_objects: { mode: "read" },
	get_object_detail: { mode: "read" },
	get_outlines: { mode: "read" },
	get_invoices: { mode: "read" },
	inspect_page_image: { mode: "read" },
	inspect_office_source: { mode: "read" },
	manage_table: { mode: "read", allow: args => String(args?.action || "") === "read" },
	edit_paragraph: { mode: "read", allow: args => String(args?.action || "list") === "list" },
	manage_annotations: { mode: "read", allow: args => String(args?.action || "list") === "list" },
	manage_header_footer: { mode: "read", allow: args => String(args?.action || "apply") === "list" },
	export_document: { mode: "export" },
	split_document: { mode: "export" },
	stitch_pages: { mode: "export" },
	extract_images: { mode: "export" },
};

function buildToolSchema(tool) {
	const rule = CROSS_TAB_TOOL_RULES[tool.name];
	if (!rule) return { name: tool.name, description: tool.description, parameters: tool.parameters };
	const tabDesc = rule.allow
		? "可选来源标签ID（见[当前状态]其他已开标签，仅只读查询action有效，留空默认当前标签）"
		: "可选来源标签ID（见[当前状态]其他已开标签，留空默认当前标签）";
	return {
		name: tool.name,
		description: tool.description,
		parameters: {
			...tool.parameters,
			properties: {
				...(tool.parameters?.properties || {}),
				tabId: { type: "integer", description: tabDesc },
			},
		},
	};
}

const TOOL_MAP = new Map(AI_TOOLS.map(t => [t.name, t]));

const ACTIVE_TOOL_SCHEMAS_VISION = AI_TOOLS.map(buildToolSchema);
const ACTIVE_TOOL_SCHEMAS_TEXT = AI_TOOLS.filter(t => !t.visionOnly).map(buildToolSchema);

function getActiveToolSchemas(visionEnabled) {
	return visionEnabled ? ACTIVE_TOOL_SCHEMAS_VISION : ACTIVE_TOOL_SCHEMAS_TEXT;
}

function formatToolLabel(name, args) {
	const tool = TOOL_MAP.get(name);
	return tool ? tool.label(args) : "调用工具";
}

function formatToolErrorLabel(err) {
	const msg = String(err?.message || err || "").trim();
	if (!msg) return "执行失败";
	if (/超时|繁忙/.test(msg)) return "操作超时";
	if (/目标标签已关闭|来源标签已关闭|目标标签不存在|标签不存在|已关闭/.test(msg)) return "标签关闭";
	if (/目标标签文档已变更|来源文档已变更|文档已变更/.test(msg)) return "文档已变";
	if (/跨标签仅支持只读|不支持跨标签/.test(msg)) return "只读受限";
	if (/未打开文档|文档无页面|未打开/.test(msg)) return "文档未开";
	if (/进入编辑|处于编辑状态/.test(msg)) return "编辑受限";
	if (/证书加密|加密方式|RSA证书/.test(msg)) return "加密受限";
	if (/跨容器混选|多容器混选/.test(msg)) return "混选受限";
	if (/页码超出|页码范围/.test(msg)) return "页码越界";
	if (/未找到指定段落/.test(msg)) return "段落缺失";
	if (/未找到指定对象/.test(msg)) return "对象缺失";
	if (/未找到贴图/.test(msg)) return "贴图缺失";
	if (/未找到指定表格|没有可编辑表格/.test(msg)) return "表格缺失";
	if (/未找到缓存/.test(msg)) return "缓存过期";
	if (/不是外部Office文档|不包含结构化电子发票|无法定位电子发票/.test(msg)) return "格式不符";
	if (/不支持|未知工具/.test(msg)) return "暂不支持";
	if (/缺少|不能为空|请提供|请至少填写|未提供/.test(msg)) return "参数缺失";
	if (/无效|必须为|须为|至少需要|仅支持单个|越界/.test(msg)) return "参数无效";
	return "执行失败";
}

function formatRequestErrorLabel(err) {
	if (isContextOverflowError(err)) return "内容超限";
	if (isPayloadTooLargeError(err)) return "载荷过大";
	const status = Number(err?.status) || 0;
	const msg = String(err?.message || err || "");
	if (status === 401 || /unauthorized|invalid.*api.?key|authentication/i.test(msg)) return "鉴权失败";
	if (status === 403 || /forbidden|permission denied/i.test(msg)) return "权限不足";
	if (status === 404 || /model.*not.*(found|exist)|not found/i.test(msg)) return "模型无效";
	if (status === 429 || /rate limit|too many requests|quota/i.test(msg)) return "频率受限";
	if (status >= 500 || /overloaded|unavailable|bad gateway|internal server/i.test(msg)) return "服务异常";
	if (/timeout|timed out|deadline/i.test(msg)) return "响应超时";
	if (/network|fetch failed|failed to fetch|econn|broken pipe|eof/i.test(msg)) return "网络异常";
	return "接口异常";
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

function loadCachedModelLimits() {
	const map = new Map();
	try {
		const raw = localStorage.getItem(MODEL_LIMITS_KEY);
		if (raw) {
			const parsed = JSON.parse(raw);
			if (parsed && typeof parsed === "object") {
				for (const [name, entries] of Object.entries(parsed)) {
					if (!entries || typeof entries !== "object") continue;
					const inner = new Map();
					for (const [modelId, lim] of Object.entries(entries)) {
						if (!modelId || !lim || typeof lim !== "object") continue;
						const inputLimit = parsePositiveInt(lim.inputLimit);
						const totalContext = parsePositiveInt(lim.totalContext);
						const outputLimit = parsePositiveInt(lim.outputLimit);
						if (inputLimit || totalContext || outputLimit) {
							inner.set(modelId, { inputLimit, totalContext, outputLimit });
						}
					}
					if (inner.size) map.set(name, inner);
				}
			}
		}
	} catch {}
	return map;
}

function saveCachedModelLimits(map, validNames) {
	try {
		const out = {};
		const allow = validNames ? new Set(validNames) : null;
		for (const [name, inner] of map.entries()) {
			if (allow && !allow.has(name)) continue;
			if (!(inner instanceof Map) || !inner.size) continue;
			const obj = {};
			for (const [modelId, lim] of inner.entries()) {
				const inputLimit = parsePositiveInt(lim?.inputLimit);
				const totalContext = parsePositiveInt(lim?.totalContext);
				const outputLimit = parsePositiveInt(lim?.outputLimit);
				if (inputLimit || totalContext || outputLimit) {
					obj[modelId] = { inputLimit, totalContext, outputLimit };
				}
			}
			if (Object.keys(obj).length) out[name] = obj;
		}
		localStorage.setItem(MODEL_LIMITS_KEY, JSON.stringify(out));
	} catch {}
}

async function saveIntelligenceConfig(cfg) {
	const normalized = window.ofdgoConfig.normalizeIntelligence(cfg);
	const profiles = normalized.profiles.map(p => ({
		name: p.name,
		protocol: p.protocol,
		endpoint: p.endpoint,
		key: p.key,
		model: p.model,
	}));
	if (nativeHost) {
		return window.ofdgoConfig.normalizeIntelligence(await nativeHost.call("intelligence", {
			enabled: normalized.enabled,
			current: normalized.current,
			profiles,
		}));
	}
	return window.ofdgoConfig.write({ intelligence: { ...normalized, profiles } }).intelligence;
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
	return /context[_ -]?length|maximum context|too many tokens|token limit|exceeds.*(context|limit|window)|prompt is too long|input is too long|request too large/i.test(msg);
}

function isPayloadTooLargeError(err) {
	if (Number(err?.status) === 413) return true;
	const msg = String(err?.message || err || "");
	return /http 413|payload too large|request entity too large/i.test(msg);
}

function isVisionUnsupportedError(err) {
	const msg = String(err?.message || err || "");
	if (!msg) return false;
	if (/(corrupt|malformed|decode|invalid base64|base64|too large|file size|dimensions|resolution|aspect ratio|image format|media[_ ]?type|mime|download.*image|fetch.*image|图片格式|图像格式|无法解码|图片过大|图片损坏)/i.test(msg)) {
		return false;
	}
	return /(does not support|do not support|not support|unsupported|cannot (?:read|process|accept|handle)|not allow|not accept|no vision|without vision|text[- ]only|only text)[^.\n]{0,40}\b(image|images|vision|multimodal|input_image|image_url|visual)\b/i.test(msg)
		|| /\b(image(?:s| input|_url)?|input_image|vision|multimodal)\b[^.\n]{0,40}(is not supported|are not supported|not supported|unsupported|not allowed|not accepted|disabled|unavailable|only text|text[- ]only)/i.test(msg)
		|| /(unknown|unrecognized|unsupported)\s+(?:content\s+)?(?:block\s+|part\s+|item\s+)?type[^.\n]{0,30}\b(image|input_image|image_url)\b/i.test(msg)
		|| /(不支持|仅支持纯文本|无视觉|未开启视觉).{0,16}(图片|图像|视觉|多模态|识图)|(图片|图像|视觉|多模态|识图).{0,16}(不支持|不可用|未开启)/.test(msg);
}

function isToolOutputArrayUnsupportedError(err) {
	if (!err || isVisionUnsupportedError(err)) return false;
	const status = Number(err.status) || 0;
	if (status && status !== 400 && status !== 422) return false;
	const msg = String(err.message || err || "");
	return /(function_call_output|input\[\d+\]\.output|\boutput\b).*(string|expected.*string|invalid.*type|must be a string|cannot be.*array|array.*not.*support)|invalid_type.*\boutput\b/i.test(msg);
}

function isGeminiInteractionResetError(err) {
	if (!err) return false;
	const status = Number(err.status) || 0;
	if (status && status !== 400 && status !== 404) return false;
	const msg = String(err.message || err || "");
	return /(previous_interaction|interaction.*(not found|expired|invalid|closed|failed)|function_result|tool.*call.*match)/i.test(msg);
}

function isRetryableStreamError(err) {
	if (!err || err.name === "AbortError") return false;
	if (err.incompleteStream) return true;
	const status = Number(err.status) || 0;
	if (status === 429 || status === 500 || status === 502 || status === 503 || status === 504) return true;
	const msg = String(err.message || err || "");
	return /rate limit|too many requests|overloaded|temporarily unavailable|bad gateway|gateway timeout|network|fetch failed|econnreset|eof|broken pipe|timeout/i.test(msg);
}

function abortableDelay(ms, signal) {
	return new Promise((resolve, reject) => {
		if (signal?.aborted) {
			reject(new DOMException("已中止请求", "AbortError"));
			return;
		}
		const timer = window.setTimeout(() => {
			signal?.removeEventListener("abort", onAbort);
			resolve();
		}, ms);
		const onAbort = () => {
			window.clearTimeout(timer);
			reject(new DOMException("已中止请求", "AbortError"));
		};
		signal?.addEventListener("abort", onAbort, { once: true });
	});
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

function isPlainObject(val) {
	return Boolean(val && typeof val === "object" && !Array.isArray(val));
}

function parseToolArguments(raw, fallbackObj = null) {
	if (typeof raw === "string") {
		const trimmed = raw.trim();
		if (!trimmed) return { args: isPlainObject(fallbackObj) ? fallbackObj : {}, parseError: false };
		try {
			const parsed = JSON.parse(trimmed);
			if (isPlainObject(parsed)) return { args: parsed, parseError: false };
			return { args: {}, parseError: true };
		} catch {
			return { args: {}, parseError: true };
		}
	}
	if (raw !== undefined && raw !== null) {
		if (isPlainObject(raw)) return { args: raw, parseError: false };
		return { args: {}, parseError: true };
	}
	return { args: isPlainObject(fallbackObj) ? fallbackObj : {}, parseError: false };
}

function collectOpenAIFunctionCall(item, toolCalls) {
	if (item?.type !== "function_call") return;
	const { args: parsedArgs, parseError } = parseToolArguments(item.arguments);
	toolCalls.push({ id: item.call_id || item.id, name: item.name, args: parsedArgs, parseError });
}

async function probeGeminiModelAvailable(ep, headers, name, signal) {
	try {
		const resp = await aiFetch({
			url: `${ep}/models/${encodeURIComponent(name)}:countTokens`,
			method: "POST",
			headers,
			body: '{"contents":[{"parts":[{"text":"hi"}]}]}',
		}, signal);
		if (resp.ok) return true;
		if (resp.status === 404 || resp.status === 403 || resp.status === 400) return false;
		return true;
	} catch (err) {
		if (err?.name === "AbortError") throw err;
		return true;
	}
}

async function fetchAIModels(protocol, profile, signal) {
	const { ep, key } = validateProfile({ ...profile, protocol }, false);
	if (protocol === "gemini") {
		const resp = await aiFetch({
			url: `${ep}/models?pageSize=200`,
			method: "GET",
			headers: buildProtocolHeaders(protocol, key, false),
		}, signal);
		if (!resp.ok) throw new Error(parseAPIError(resp.body, resp.status));
		const data = JSON.parse(resp.body || "{}");
		const list = Array.isArray(data.models) ? data.models : [];
		const allCandidates = list
			.filter(m => Array.isArray(m.supportedGenerationMethods) && m.supportedGenerationMethods.includes("generateContent"))
			.map(m => ({
				name: String(m.name || "").replace(/^models\//, ""),
				canCount: m.supportedGenerationMethods.includes("countTokens"),
				limits: extractModelLimits("gemini", m),
			}))
			.filter(m => m.name && !GEMINI_NON_CHAT_RE.test(m.name));
		const candidates = [];
		let filteredCount = 0;
		for (const item of allCandidates) {
			if (isModelContextAllowed(item.limits)) candidates.push(item);
			else filteredCount++;
		}
		const probeHeaders = buildProtocolHeaders(protocol, key, true);
		const keep = new Array(candidates.length).fill(true);
		let cursor = 0;
		const workers = Math.min(6, candidates.length);
		await Promise.all(Array.from({ length: workers }, async () => {
			while (cursor < candidates.length) {
				const idx = cursor++;
				const item = candidates[idx];
				if (!item.canCount) continue;
				keep[idx] = await probeGeminiModelAvailable(ep, probeHeaders, item.name, signal);
			}
		}));
		const probed = candidates.filter((_, idx) => keep[idx]);
		const finalList = probed.length ? probed : candidates;
		const limits = new Map();
		for (const item of finalList) {
			if (item.limits.inputLimit || item.limits.totalContext || item.limits.outputLimit) {
				limits.set(item.name, item.limits);
			}
		}
		return { models: finalList.map(item => item.name), limits, filteredCount };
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
	const models = [];
	const limits = new Map();
	let filteredCount = 0;
	for (const m of items) {
		const id = String(m?.id || "").trim();
		if (!id) continue;
		const lim = extractModelLimits(protocol, m);
		if (!isModelContextAllowed(lim)) {
			filteredCount++;
			continue;
		}
		models.push(id);
		if (lim.inputLimit || lim.totalContext || lim.outputLimit) limits.set(id, lim);
	}
	return { models, limits, filteredCount };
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
		body = { model, max_tokens: 64, messages: [{ role: "user", content: AI_PROMPTS.testPing }] };
	} else {
		url = `${ep}/responses`;
		body = { model, input: AI_PROMPTS.testPing, store: false, max_output_tokens: 64 };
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
		const items = Array.isArray(data?.steps) ? data.steps : (Array.isArray(data?.outputs) ? data.outputs : []);
		return items
			.filter(o => o && o.type !== "thought")
			.map(o => typeof o.text === "string" ? o.text : (Array.isArray(o.content) ? o.content.filter(c => c && c.type !== "thought" && typeof c.text === "string").map(c => c.text).join("") : ""))
			.filter(Boolean)
			.join("\n")
			.trim();
	}
	if (protocol === "anthropic") {
		resp = await aiFetch({ url: `${ep}/messages`, method: "POST", headers, body: JSON.stringify({ model, max_tokens: 4096, messages: [{ role: "user", content: prompt }] }) }, signal);
		if (!resp.ok) return "";
		const data = JSON.parse(resp.body || "{}");
		const blocks = Array.isArray(data?.content) ? data.content : [];
		return blocks.filter(b => b?.type === "text" && b.text).map(b => b.text).join("\n").trim();
	}
	resp = await aiFetch({ url: `${ep}/responses`, method: "POST", headers, body: JSON.stringify({ model, input: prompt, store: false, max_output_tokens: 4096 }) }, signal);
	if (!resp.ok) return "";
	const data = JSON.parse(resp.body || "{}");
	if (typeof data?.output_text === "string" && data.output_text.trim()) return data.output_text.trim();
	const items = Array.isArray(data?.output) ? data.output : [];
	return items
		.filter(it => it && it.type !== "reasoning")
		.flatMap(it => Array.isArray(it.content) ? it.content : [])
		.filter(c => c && c.type !== "reasoning_text" && typeof c.text === "string")
		.map(c => c.text)
		.join("\n")
		.trim();
}

const toolsSchemaCache = new WeakMap();

function getCachedToolSchemas(tools) {
	if (!Array.isArray(tools)) return { openai: [], anthropic: [], gemini: [], tokens: 0 };
	let cached = toolsSchemaCache.get(tools);
	if (!cached) {
		const openai = tools.map(t => ({ type: "function", name: t.name, description: t.description, parameters: t.parameters }));
		const anthropic = tools.map(t => ({ name: t.name, description: t.description, input_schema: t.parameters }));
		cached = { openai, anthropic, gemini: openai, tokens: estimatePayloadTokens(tools) };
		toolsSchemaCache.set(tools, cached);
	}
	return cached;
}

async function streamTurnGemini(profile, systemPrompt, tools, session, inputPayload, onDelta, signal) {
	const { ep, key, model } = validateProfile(profile, true);
	const toolSchemas = getCachedToolSchemas(tools);
	const body = {
		model,
		stream: true,
		tools: toolSchemas.gemini,
		input: inputPayload,
	};
	if (session.geminiInteractionId) body.previous_interaction_id = session.geminiInteractionId;
	else body.system_instruction = systemPrompt;
	const reqStart = performance.now();
	let firstDeltaAt = 0;
	let lastDeltaAt = 0;
	let text = "";
	let thinking = "";
	let textEstTokens = 0;
	let thinkEstTokens = 0;
	let inputTokens = 0;
	let outputTokens = 0;
	let thoughtTokens = 0;
	let truncated = false;
	let streamCompleted = false;
	let interactionId = session.geminiInteractionId || "";
	const steps = new Map();
	const stepsById = new Map();
	const toolCalls = [];
	const findStep = obj => {
		const primaryKey = obj.index ?? obj.step_id ?? obj.step?.id;
		if (primaryKey != null && steps.has(primaryKey)) return steps.get(primaryKey);
		const stepId = obj.step_id ?? obj.step?.id;
		if (stepId != null && stepsById.has(stepId)) return stepsById.get(stepId);
		return undefined;
	};
	const emitDelta = delta => {
		const now = performance.now();
		if (!firstDeltaAt) firstDeltaAt = now;
		lastDeltaAt = now;
		onDelta(delta);
	};
	await runSSEStream({
		url: `${ep}/interactions?alt=sse`,
		method: "POST",
		headers: buildProtocolHeaders("gemini", key, true),
		body: JSON.stringify(body),
	}, (ev, obj) => {
		const type = obj.event_type || ev;
		if (type === "error" || type === "interaction.failed" || obj.interaction?.status === "failed") {
			throw new Error(obj.error?.message || obj.interaction?.error?.message || obj.message || "模型返回错误");
		}
		if (type === "interaction.cancelled" || obj.interaction?.status === "cancelled") {
			const err = new Error("模型响应流异常中断");
			err.incompleteStream = true;
			throw err;
		}
		if (obj.interaction?.id) interactionId = obj.interaction.id;
		const status = obj.interaction?.status;
		if (type === "interaction.incomplete" || status === "incomplete" || obj.finish_reason === "MAX_TOKENS") truncated = true;
		if (
			type === "interaction.completed"
			|| type === "interaction.complete"
			|| type === "interaction.incomplete"
			|| obj.finish_reason
			|| status === "completed"
			|| status === "requires_action"
			|| status === "incomplete"
		) streamCompleted = true;
		const u = obj.interaction?.usage;
		if (u && typeof u === "object") {
			const inTok = (Number(u.total_input_tokens) || 0) || (Number(u.total_cached_tokens) || 0);
			const oTok = Number(u.total_output_tokens) || 0;
			const tTok = Number(u.total_thought_tokens) || 0;
			const totTok = Number(u.total_tokens) || 0;
			if (inTok > 0) inputTokens = inTok;
			if (tTok > 0) thoughtTokens = tTok;
			if (totTok > inTok && inTok > 0) outputTokens = totTok - inTok;
			else if (oTok + tTok > 0) outputTokens = oTok + tTok;
		}
		if (type === "step.start" && obj.step) {
			const k = obj.index ?? obj.step_id ?? obj.step.id;
			const rawArgs = obj.step.arguments;
			const entry = {
				type: obj.step.type,
				name: obj.step.name || "",
				callId: obj.step.call_id || obj.step.id || String(k),
				argsText: typeof rawArgs === "string" ? rawArgs : "",
				argsObj: isPlainObject(rawArgs) ? rawArgs : null,
				argsInvalid: rawArgs !== undefined && rawArgs !== null && typeof rawArgs !== "string" && !isPlainObject(rawArgs),
			};
			steps.set(k, entry);
			if (obj.step.id != null) stepsById.set(obj.step.id, entry);
			if (obj.step_id != null) stepsById.set(obj.step_id, entry);
			return;
		}
		if (type === "step.delta" && obj.delta) {
			const step = findStep(obj);
			const d = obj.delta;
			if (d.type === "text" && typeof d.text === "string") {
				if (step?.type === "thought") {
					thinking += d.text;
					thinkEstTokens += estimateTokens(d.text);
					emitDelta({ type: "thinking", text: d.text });
				} else {
					text += d.text;
					textEstTokens += estimateTokens(d.text);
					emitDelta({ type: "text", text: d.text });
				}
			} else if ((d.type === "arguments_delta" || d.type === "arguments") && step) {
				const frag = typeof d.arguments === "string" ? d.arguments : (typeof d.text === "string" ? d.text : "");
				if (frag) {
					step.argsText += frag;
					emitDelta({ type: "tool", text: frag });
				} else if (isPlainObject(d.arguments)) {
					step.argsObj = d.arguments;
				}
			}
			return;
		}
		if (type === "step.stop") {
			const step = findStep(obj);
			if (step?.type === "function_call") {
				const stopArgs = obj.step?.arguments;
				const initialArgs = isPlainObject(step.argsObj) && Object.keys(step.argsObj).length
					? step.argsObj
					: (isPlainObject(stopArgs) && Object.keys(stopArgs).length ? stopArgs : null);
				const rawText = step.argsText.trim() || (typeof stopArgs === "string" ? stopArgs.trim() : "");
				const parsed = rawText
					? parseToolArguments(rawText)
					: { args: initialArgs || {}, parseError: Boolean(!initialArgs && step.argsInvalid) };
				toolCalls.push({ id: step.callId, name: step.name, args: parsed.args, parseError: parsed.parseError });
			}
			return;
		}
		if (type === "interaction.completed" || type === "interaction.complete" || type === "interaction.incomplete") {
			const finalItems = Array.isArray(obj.interaction?.steps)
				? obj.interaction.steps
				: (Array.isArray(obj.interaction?.outputs) ? obj.interaction.outputs : []);
			const seenMap = new Map(toolCalls.map(c => [c.id, c]));
			const hadStreamText = Boolean(text);
			for (const out of finalItems) {
				if (!out || typeof out !== "object") continue;
				if (out.type === "function_call") {
					const cid = out.call_id || out.id || String(toolCalls.length);
					const existing = seenMap.get(cid);
					if (!existing) {
						const { args: parsedArgs, parseError } = parseToolArguments(out.arguments);
						const entry = { id: cid, name: out.name || "", args: parsedArgs, parseError };
						seenMap.set(cid, entry);
						toolCalls.push(entry);
					} else if ((!existing.args || !Object.keys(existing.args).length) && out.arguments) {
						const { args: parsedArgs, parseError } = parseToolArguments(out.arguments);
						if (!parseError && Object.keys(parsedArgs).length) {
							existing.args = parsedArgs;
							existing.parseError = false;
						}
					}
				} else if ((out.type === "model_output" || out.type === "text") && !hadStreamText) {
					const outText = typeof out.text === "string"
						? out.text
						: (Array.isArray(out.content) ? out.content.filter(c => c && c.type !== "thought" && typeof c.text === "string").map(c => c.text).join("") : "");
					if (outText) {
						text += outText;
						textEstTokens += estimateTokens(outText);
						emitDelta({ type: "text", text: outText });
					}
				}
			}
		}
	}, signal);
	if (!streamCompleted) {
		const err = new Error("模型响应流异常中断");
		err.incompleteStream = true;
		throw err;
	}
	const reqEnd = performance.now();
	const hadInteraction = Boolean(session.geminiInteractionId);
	if (interactionId) session.geminiInteractionId = interactionId;
	const addedInTok = estimatePayloadTokens(inputPayload) + (hadInteraction ? 0 : estimateSystemPromptTokens(systemPrompt) + toolSchemas.tokens);
	const stepOutEst = textEstTokens + thinkEstTokens + estimatePayloadTokens(toolCalls);
	const estInTok = Math.round((session.geminiEstTokens || 0) + addedInTok);
	const serverInputTokens = inputTokens;
	const realInTok = serverInputTokens > 0 ? serverInputTokens : estInTok;
	session.geminiEstTokens = realInTok + Math.round(outputTokens > 0 ? outputTokens : stepOutEst);
	if (!inputTokens && estInTok > 0) inputTokens = estInTok;
	return { text, thinking, toolCalls, inputTokens, serverInputTokens, outputTokens, thoughtTokens, truncated, reqStart, reqEnd, firstDeltaAt, lastDeltaAt };
}

async function streamTurnOpenAI(profile, systemPrompt, tools, session, onDelta, signal) {
	const { ep, key, model } = validateProfile(profile, true);
	const toolSchemas = getCachedToolSchemas(tools);
	const body = {
		model,
		stream: true,
		store: false,
		instructions: systemPrompt,
		tools: toolSchemas.openai,
		input: session.openaiInput,
	};
	const reqStart = performance.now();
	let firstDeltaAt = 0;
	let lastDeltaAt = 0;
	let text = "";
	let thinking = "";
	let inputTokens = 0;
	let outputTokens = 0;
	let thoughtTokens = 0;
	let truncated = false;
	let streamCompleted = false;
	const pendingFnCalls = new Map();
	const findPendingFnCall = (itemId, callId, outputIndex) => {
		if (itemId) {
			const direct = pendingFnCalls.get(itemId);
			if (direct) return direct;
			for (const v of pendingFnCalls.values()) {
				if (v.id === itemId) return v;
			}
		}
		if (callId) {
			const direct = pendingFnCalls.get(callId);
			if (direct) return direct;
			for (const v of pendingFnCalls.values()) {
				if (v.call_id === callId) return v;
			}
		}
		if (outputIndex) {
			const direct = pendingFnCalls.get(outputIndex);
			if (direct) return direct;
			for (const v of pendingFnCalls.values()) {
				if (v.output_index === outputIndex) return v;
			}
		}
		return pendingFnCalls.size === 1 ? [...pendingFnCalls.values()][0] : null;
	};
	const takePendingFnCall = (itemId, callId, outputIndex) => {
		let matched = null;
		for (const [k, v] of pendingFnCalls.entries()) {
			const hit = (itemId && (k === itemId || v.id === itemId))
				|| (callId && (k === callId || v.call_id === callId))
				|| (outputIndex && (k === outputIndex || v.output_index === outputIndex));
			if (hit) {
				if (!matched) matched = v;
				pendingFnCalls.delete(k);
			}
		}
		return matched;
	};
	const completedItems = [];
	const toolCalls = [];
	const emitDelta = delta => {
		const now = performance.now();
		if (!firstDeltaAt) firstDeltaAt = now;
		lastDeltaAt = now;
		onDelta(delta);
	};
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
		if (type === "response.cancelled" || obj.response?.status === "cancelled") {
			const err = new Error("模型响应流异常中断");
			err.incompleteStream = true;
			throw err;
		}
		if (type === "response.output_text.delta" && typeof obj.delta === "string") {
			text += obj.delta;
			emitDelta({ type: "text", text: obj.delta });
		} else if ((type === "response.reasoning_text.delta" || type === "response.reasoning_summary_text.delta") && typeof obj.delta === "string") {
			thinking += obj.delta;
			emitDelta({ type: "thinking", text: obj.delta });
		} else if (type === "response.output_item.added" && obj.item?.type === "function_call") {
			const itemId = obj.item.id != null && obj.item.id !== "" ? String(obj.item.id) : "";
			const callId = obj.item.call_id != null && obj.item.call_id !== "" ? String(obj.item.call_id) : itemId;
			const outputIndex = obj.output_index != null ? String(obj.output_index) : "";
			const key = itemId || callId || outputIndex || String(pendingFnCalls.size);
			pendingFnCalls.set(key, {
				type: "function_call",
				id: itemId,
				call_id: callId,
				output_index: outputIndex,
				name: obj.item.name || "",
				arguments: typeof obj.item.arguments === "string" ? obj.item.arguments : "",
			});
		} else if (type === "response.function_call_arguments.delta" && typeof obj.delta === "string") {
			const itemId = obj.item_id != null && obj.item_id !== "" ? String(obj.item_id) : "";
			const callId = obj.call_id != null && obj.call_id !== "" ? String(obj.call_id) : "";
			const outputIndex = obj.output_index != null ? String(obj.output_index) : "";
			const pending = findPendingFnCall(itemId, callId, outputIndex);
			if (pending) pending.arguments += obj.delta;
			emitDelta({ type: "tool", text: obj.delta });
		} else if (type === "response.output_item.done" && obj.item) {
			let doneItem = obj.item;
			if (doneItem.type === "function_call") {
				const itemId = doneItem.id != null && doneItem.id !== "" ? String(doneItem.id) : "";
				const callId = doneItem.call_id != null && doneItem.call_id !== "" ? String(doneItem.call_id) : "";
				const outIdx = obj.output_index != null ? String(obj.output_index) : "";
				const matchedPending = takePendingFnCall(itemId, callId, outIdx);
				const hasDoneArgs = typeof doneItem.arguments === "string" ? doneItem.arguments.trim().length > 0 : doneItem.arguments != null;
				if (!hasDoneArgs && matchedPending?.arguments) {
					doneItem = { ...doneItem, arguments: matchedPending.arguments };
				}
				if (!doneItem.name && matchedPending?.name) {
					doneItem = { ...doneItem, name: matchedPending.name };
				}
			}
			completedItems.push(doneItem);
			collectOpenAIFunctionCall(doneItem, toolCalls);
		} else if (type === "response.completed" || type === "response.incomplete") {
			streamCompleted = true;
			if (type === "response.incomplete" || obj.response?.status === "incomplete") truncated = true;
			const u = obj.response?.usage;
			if (u && typeof u === "object") {
				const inTok = Number(u.input_tokens) || 0;
				const outTok = Number(u.output_tokens) || 0;
				const rTok = Number(u.output_tokens_details?.reasoning_tokens) || 0;
				if (inTok > 0) inputTokens = inTok;
				if (outTok > 0) outputTokens = outTok;
				if (rTok > 0) thoughtTokens = rTok;
			}
			const mergePendingFnCall = (item, idx) => {
				if (item?.type !== "function_call") return item;
				const hasArgs = typeof item.arguments === "string" ? item.arguments.trim().length > 0 : item.arguments != null;
				if (hasArgs && item.name) return item;
				const itemId = item.id != null && item.id !== "" ? String(item.id) : "";
				const callId = item.call_id != null && item.call_id !== "" ? String(item.call_id) : "";
				const outIdx = idx != null ? String(idx) : "";
				const v = takePendingFnCall(itemId, callId, outIdx);
				if (v) {
					return { ...item, arguments: hasArgs ? item.arguments : (v.arguments || ""), name: item.name || v.name || "" };
				}
				return item;
			};
			if (Array.isArray(obj.response?.output)) {
				if (!completedItems.length) {
					for (let idx = 0; idx < obj.response.output.length; idx++) {
						const item = mergePendingFnCall(obj.response.output[idx], idx);
						completedItems.push(item);
						collectOpenAIFunctionCall(item, toolCalls);
					}
				} else {
					const seenCalls = new Set(toolCalls.map(tc => tc.id).filter(Boolean));
					for (let idx = 0; idx < obj.response.output.length; idx++) {
						const rawItem = obj.response.output[idx];
						const cid = rawItem?.type === "function_call" ? (rawItem.call_id || rawItem.id) : "";
						if (cid && !seenCalls.has(cid)) {
							seenCalls.add(cid);
							const item = mergePendingFnCall(rawItem, idx);
							completedItems.push(item);
							collectOpenAIFunctionCall(item, toolCalls);
						}
					}
				}
			}
		}
	}, signal);
	if (!streamCompleted) {
		const err = new Error("模型响应流异常中断");
		err.incompleteStream = true;
		throw err;
	}
	const reqEnd = performance.now();
	const serverInputTokens = inputTokens;
	if (!inputTokens) {
		inputTokens = Math.round(estimateSystemPromptTokens(systemPrompt) + toolSchemas.tokens + estimatePayloadTokens(session.openaiInput));
	}
	for (const item of completedItems) session.openaiInput.push(item);
	return { text, thinking, toolCalls, inputTokens, serverInputTokens, outputTokens, thoughtTokens, truncated, reqStart, reqEnd, firstDeltaAt, lastDeltaAt };
}

async function streamTurnAnthropic(profile, systemPrompt, tools, session, budget, onDelta, signal) {
	const { ep, key, model } = validateProfile(profile, true);
	const toolSchemas = getCachedToolSchemas(tools);
	const body = {
		model,
		max_tokens: budget?.requestMaxOutput || DEFAULT_OUTPUT_TOKENS,
		stream: true,
		system: systemPrompt,
		tools: toolSchemas.anthropic,
		messages: session.anthropicMessages,
	};
	const reqStart = performance.now();
	let firstDeltaAt = 0;
	let lastDeltaAt = 0;
	let text = "";
	let thinking = "";
	let baseIn = 0;
	let cacheReadIn = 0;
	let cacheCreateIn = 0;
	let outputTokens = 0;
	let thoughtTokens = 0;
	let truncated = false;
	let streamCompleted = false;
	let hasStopReason = false;
	const blocks = new Map();
	const toolCalls = [];
	const emitDelta = delta => {
		const now = performance.now();
		if (!firstDeltaAt) firstDeltaAt = now;
		lastDeltaAt = now;
		onDelta(delta);
	};
	const applyUsage = u => {
		if (!u || typeof u !== "object") return;
		const iTok = Number(u.input_tokens) || 0;
		const crTok = Number(u.cache_read_input_tokens) || 0;
		const ccTok = Number(u.cache_creation_input_tokens) || 0;
		const oTok = Number(u.output_tokens) || 0;
		const tTok = Number(u.output_tokens_details?.thinking_tokens) || Number(u.thinking_tokens) || 0;
		if (iTok > 0) baseIn = iTok;
		if (crTok > 0) cacheReadIn = crTok;
		if (ccTok > 0) cacheCreateIn = ccTok;
		if (oTok > 0) outputTokens = oTok;
		if (tTok > 0) thoughtTokens = tTok;
	};
	await runSSEStream({
		url: `${ep}/messages`,
		method: "POST",
		headers: buildProtocolHeaders("anthropic", key, true),
		body: JSON.stringify(body),
	}, (ev, obj) => {
		const type = obj.type || ev;
		if (type === "error") throw new Error(obj.error?.message || obj.message || "模型返回错误");
		if (type === "message_start") {
			applyUsage(obj.message?.usage);
			return;
		}
		if (type === "message_delta") {
			if (obj.delta?.stop_reason) hasStopReason = true;
			if (obj.delta?.stop_reason === "max_tokens") truncated = true;
			applyUsage(obj.usage);
			return;
		}
		if (type === "message_stop") {
			streamCompleted = true;
			return;
		}
		if (type === "content_block_start" && obj.content_block) {
			const b = obj.content_block;
			if (b.type === "thinking") {
				const initThinking = typeof b.thinking === "string" ? b.thinking : "";
				blocks.set(obj.index, { type: "thinking", thinking: initThinking, signature: b.signature || "" });
				if (initThinking) {
					thinking += initThinking;
					emitDelta({ type: "thinking", text: initThinking });
				}
			} else if (b.type === "redacted_thinking") {
				blocks.set(obj.index, { type: "redacted_thinking", data: b.data || "" });
			} else if (b.type === "text") {
				const initText = typeof b.text === "string" ? b.text : "";
				blocks.set(obj.index, { type: "text", text: initText });
				if (initText) {
					text += initText;
					emitDelta({ type: "text", text: initText });
				}
			} else if (b.type === "tool_use") {
				const initialInput = isPlainObject(b.input) && Object.keys(b.input).length ? b.input : null;
				const invalidInitial = b.input !== undefined && b.input !== null && !isPlainObject(b.input);
				blocks.set(obj.index, { type: "tool_use", id: b.id, name: b.name, inputText: "", initialInput, invalidInitial });
			}
			return;
		}
		if (type === "content_block_delta" && obj.delta) {
			const block = blocks.get(obj.index);
			const d = obj.delta;
			if (!block) return;
			if (d.type === "text_delta" && typeof d.text === "string") {
				block.text += d.text;
				text += d.text;
				emitDelta({ type: "text", text: d.text });
			} else if (d.type === "thinking_delta" && typeof d.thinking === "string") {
				block.thinking += d.thinking;
				thinking += d.thinking;
				emitDelta({ type: "thinking", text: d.thinking });
			} else if (d.type === "signature_delta" && typeof d.signature === "string") {
				block.signature += d.signature;
			} else if (d.type === "input_json_delta" && typeof d.partial_json === "string") {
				block.inputText += d.partial_json;
				emitDelta({ type: "tool", text: d.partial_json });
			}
		}
	}, signal);
	if (!streamCompleted && !hasStopReason) {
		const err = new Error("模型响应流异常中断");
		err.incompleteStream = true;
		throw err;
	}
	const reqEnd = performance.now();
	const serverInputTokens = baseIn + cacheReadIn + cacheCreateIn;
	let inputTokens = serverInputTokens;
	if (!inputTokens) {
		inputTokens = Math.round(estimateSystemPromptTokens(systemPrompt) + toolSchemas.tokens + estimatePayloadTokens(session.anthropicMessages));
	}
	const assistantContent = [];
	for (const idx of [...blocks.keys()].sort((a, b) => a - b)) {
		const b = blocks.get(idx);
		if (b.type === "thinking") {
			const item = { type: "thinking", thinking: b.thinking };
			if (b.signature) item.signature = b.signature;
			assistantContent.push(item);
		} else if (b.type === "redacted_thinking") {
			assistantContent.push({ type: "redacted_thinking", data: b.data });
		} else if (b.type === "text") {
			if (b.text) assistantContent.push({ type: "text", text: b.text });
		} else if (b.type === "tool_use") {
			const parsed = b.inputText.trim()
				? parseToolArguments(b.inputText)
				: { args: b.initialInput || {}, parseError: Boolean(!b.initialInput && b.invalidInitial) };
			assistantContent.push({ type: "tool_use", id: b.id, name: b.name, input: parsed.args });
			toolCalls.push({ id: b.id, name: b.name, args: parsed.args, parseError: parsed.parseError });
		}
	}
	if (assistantContent.length) {
		session.anthropicMessages.push({ role: "assistant", content: assistantContent });
	}
	return { text, thinking, toolCalls, inputTokens, serverInputTokens, outputTokens, thoughtTokens, truncated, reqStart, reqEnd, firstDeltaAt, lastDeltaAt };
}

function isRealUserTurnItem(item) {
	if (!item || item.role !== "user") return false;
	if (typeof item.content === "string") return true;
	if (!Array.isArray(item.content) || !item.content.length) return false;
	if (item.content.some(p => p?.type === "tool_result")) return false;
	if (item.content.some(p => p?.type === "input_text" && p.text === AI_PROMPTS.imagePreviewLabel)) return false;
	return true;
}

function findUserTurnIndices(list) {
	const starts = [];
	for (let i = 0; i < list.length; i++) {
		if (isRealUserTurnItem(list[i])) starts.push(i);
	}
	return starts;
}

function sanitizeOpenAIInput(list) {
	if (!Array.isArray(list) || !list.length) return;
	const out = [];
	let pendingReasoning = [];
	const brokenText = JSON.stringify({ error: "上次操作未完成" });
	let i = 0;
	while (i < list.length) {
		const item = list[i];
		if (!item || typeof item !== "object") {
			i++;
			continue;
		}
		if (item.type === "reasoning") {
			pendingReasoning.push(item);
			i++;
			continue;
		}
		if (item.type === "function_call_output") {
			i++;
			continue;
		}
		if (item.type === "function_call") {
			const groupItems = [];
			const callIds = [];
			const seenIds = new Set();
			while (i < list.length) {
				const cur = list[i];
				if (!cur || typeof cur !== "object") {
					i++;
					continue;
				}
				if (cur.type === "function_call" || cur.type === "reasoning" || (cur.role === "assistant" && cur.type !== "function_call_output")) {
					groupItems.push(cur);
					if (cur.type === "function_call") {
						const cid = cur.call_id || cur.id;
						if (cid && !seenIds.has(cid)) {
							seenIds.add(cid);
							callIds.push(cid);
						}
					}
					i++;
					continue;
				}
				break;
			}
			const wanted = new Set(callIds);
			const matched = new Map();
			const deferredUsers = [];
			while (i < list.length) {
				const cur = list[i];
				if (!cur || typeof cur !== "object") {
					i++;
					continue;
				}
				if (cur.type === "function_call_output") {
					if (cur.call_id && wanted.has(cur.call_id) && !matched.has(cur.call_id)) {
						matched.set(cur.call_id, cur);
					}
					i++;
					continue;
				}
				if (cur.role === "user" && !isRealUserTurnItem(cur) && matched.size < wanted.size) {
					deferredUsers.push(cur);
					i++;
					continue;
				}
				break;
			}
			const hasNext = i < list.length;
			if (!callIds.length) {
				pendingReasoning = [];
				continue;
			}
			if (matched.size < callIds.length && !hasNext) {
				pendingReasoning = [];
				continue;
			}
			out.push(...pendingReasoning, ...groupItems);
			pendingReasoning = [];
			for (const cid of callIds) {
				out.push(matched.get(cid) || { type: "function_call_output", call_id: cid, output: brokenText });
			}
			out.push(...deferredUsers);
			continue;
		}
		if (item.role === "user") {
			pendingReasoning = [];
			out.push(item);
		} else {
			out.push(...pendingReasoning, item);
			pendingReasoning = [];
		}
		i++;
	}
	let changed = out.length !== list.length;
	for (let k = 0; !changed && k < out.length; k++) {
		if (out[k] !== list[k]) changed = true;
	}
	if (changed) {
		list.splice(0, list.length, ...out);
		itemMetricsVersion++;
	}
}

function normalizeAnthropicBlocks(content) {
	if (Array.isArray(content)) {
		let dirty = false;
		for (let i = 0; i < content.length; i++) {
			const b = content[i];
			if (!b || (b.type === "thinking" && !b.signature) || (b.type === "tool_use" && !isPlainObject(b.input))) {
				dirty = true;
				break;
			}
		}
		if (!dirty) return content;
		return content
			.filter(b => b && !(b.type === "thinking" && !b.signature))
			.map(b => b.type === "tool_use" && !isPlainObject(b.input) ? { ...b, input: {} } : b);
	}
	const text = String(content || "");
	return text ? [{ type: "text", text }] : [];
}

function sanitizeAnthropicMessages(list) {
	if (!Array.isArray(list) || !list.length) return;
	const brokenText = JSON.stringify({ error: "上次操作未完成" });
	const normalized = [];
	for (let k = 0; k < list.length; k++) {
		const msg = list[k];
		if (!msg || (msg.role !== "user" && msg.role !== "assistant")) continue;
		const blocks = normalizeAnthropicBlocks(msg.content);
		if (!blocks.length) continue;
		normalized.push(blocks === msg.content ? msg : { role: msg.role, content: blocks });
	}
	const out = [];
	let i = 0;
	while (i < normalized.length) {
		const msg = normalized[i];
		if (!out.length && msg.role !== "user") {
			i++;
			continue;
		}
		if (msg.role === "user") {
			let hasToolResult = false;
			for (let j = 0; j < msg.content.length; j++) {
				if (msg.content[j].type === "tool_result") { hasToolResult = true; break; }
			}
			if (!hasToolResult) {
				out.push(msg);
			} else {
				const clean = msg.content.filter(b => b.type !== "tool_result");
				if (clean.length) out.push({ role: "user", content: clean });
			}
			i++;
			continue;
		}
		const toolUses = msg.content.filter(b => b.type === "tool_use" && b.id);
		if (!toolUses.length) {
			out.push(msg);
			i++;
			continue;
		}
		const next = normalized[i + 1];
		const wanted = [...new Set(toolUses.map(b => b.id))];
		const wantedSet = new Set(wanted);
		if (!next || next.role !== "user") {
			if (i + 1 >= normalized.length) {
				i++;
				continue;
			}
			out.push(msg);
			out.push({
				role: "user",
				content: wanted.map(id => ({ type: "tool_result", tool_use_id: id, is_error: true, content: [{ type: "text", text: brokenText }] })),
			});
			i++;
			continue;
		}
		const resultMap = new Map();
		const extras = [];
		for (const b of next.content) {
			if (b.type === "tool_result") {
				if (b.tool_use_id && wantedSet.has(b.tool_use_id) && !resultMap.has(b.tool_use_id)) {
					resultMap.set(b.tool_use_id, b);
				}
			} else {
				extras.push(b);
			}
		}
		if (!resultMap.size && !extras.length && i + 2 >= normalized.length) {
			i += 2;
			continue;
		}
		const fixedResults = wanted.map(id => resultMap.get(id) || { type: "tool_result", tool_use_id: id, is_error: true, content: [{ type: "text", text: brokenText }] });
		const nextBlocks = [...fixedResults, ...extras];
		let sameNext = nextBlocks.length === next.content.length;
		for (let j = 0; sameNext && j < nextBlocks.length; j++) {
			if (nextBlocks[j] !== next.content[j]) sameNext = false;
		}
		out.push(msg);
		out.push(sameNext ? next : { role: "user", content: nextBlocks });
		i += 2;
	}
	const merged = [];
	let mergedAny = false;
	for (const msg of out) {
		const prev = merged[merged.length - 1];
		if (prev && prev.role === msg.role) {
			const combined = { role: prev.role, content: [...prev.content, ...msg.content] };
			invalidateItemMetrics(combined);
			merged[merged.length - 1] = combined;
			mergedAny = true;
		} else merged.push(msg);
	}
	let changed = mergedAny || merged.length !== list.length;
	for (let k = 0; !changed && k < merged.length; k++) {
		if (merged[k] !== list[k]) changed = true;
	}
	if (changed) {
		list.splice(0, list.length, ...merged);
		itemMetricsVersion++;
	}
}

function downgradeOpenAIToolOutputImages(session) {
	const oa = session.openaiInput;
	if (!Array.isArray(oa) || !oa.length) return false;
	const next = [];
	let changed = false;
	let i = 0;
	while (i < oa.length) {
		if (oa[i]?.type === "function_call_output") {
			const groupImages = [];
			while (i < oa.length && oa[i]?.type === "function_call_output") {
				const item = oa[i++];
				if (Array.isArray(item.output)) {
					changed = true;
					const texts = [];
					for (const part of item.output) {
						if (part?.type === "input_image" && part.image_url) groupImages.push(part);
						else if (typeof part?.text === "string" && part.text) texts.push(part.text);
					}
					next.push({ ...item, output: texts.join("\n") || "{}" });
				} else {
					next.push(item);
				}
			}
			if (groupImages.length) {
				next.push({
					role: "user",
					content: [{ type: "input_text", text: AI_PROMPTS.imagePreviewLabel }, ...groupImages],
				});
			}
			continue;
		}
		next.push(oa[i++]);
	}
	if (changed) {
		oa.splice(0, oa.length, ...next);
		itemMetricsVersion++;
	}
	return changed;
}

function estimateSystemPromptTokens(text) {
	const str = String(text || "");
	if (str === lastSystemPromptText) return lastSystemPromptTokens;
	lastSystemPromptText = str;
	lastSystemPromptTokens = estimateTokens(str);
	return lastSystemPromptTokens;
}

function invalidateItemMetrics(item) {
	if (!item || typeof item !== "object") return;
	itemMetricsVersion++;
	if (Object.prototype.hasOwnProperty.call(item, "_estTokens")) item._estTokens = -1;
}

function setHiddenMetric(item, key, value) {
	if (!item || typeof item !== "object") return;
	if (Object.prototype.hasOwnProperty.call(item, key)) {
		item[key] = value;
	} else {
		Object.defineProperty(item, key, { value, enumerable: false, writable: true, configurable: true });
	}
}

function pruneSession(session, budget = null, { keepRecentTurns = KEEP_RECENT_TURNS, keepInTurnTools = KEEP_IN_TURN_FULL_TOOLS } = {}) {
	const store = session?.contentStore || null;
	const foldLimit = Math.max(400, budget?.foldToolTokens || 1000);
	const needsFoldText = (owner, text, extra = 0) => {
		if (typeof text !== "string" || text.length * 0.65 <= foldLimit) return false;
		if (owner && typeof owner === "object") {
			const cached = owner._estTokens;
			if (typeof cached === "number" && cached >= 0) return cached - extra > foldLimit;
			const est = estimateTokens(text);
			setHiddenMetric(owner, "_estTokens", est + extra);
			return est > foldLimit;
		}
		return estimateTokens(text) > foldLimit;
	};
	const oa = session.openaiInput;
	const oaUserIdx = findUserTurnIndices(oa);
	const oaImageCutoff = oaUserIdx.length > 1 ? oaUserIdx[oaUserIdx.length - 1] : 0;
	const oaToolCutoff = keepRecentTurns <= 0
		? oaImageCutoff
		: (oaUserIdx.length > keepRecentTurns ? oaUserIdx[oaUserIdx.length - keepRecentTurns] : 0);
	const oaCurImages = [];
	const oaCurTurnTools = [];
	for (let i = 0; i < oa.length; i++) {
		const item = oa[i];
		if (!item) continue;
		if (item.role === "user" && Array.isArray(item.content) && item.content.some(p => p?.type === "input_image")) {
			if (i < oaImageCutoff) {
				item.content = item.content.map(p => p?.type === "input_image" ? { type: "input_text", text: AI_PROMPTS.omittedImage } : p);
				invalidateItemMetrics(item);
			} else if (!isRealUserTurnItem(item)) {
				oaCurImages.push({ field: "content", item });
			}
		}
		if (item.type === "function_call_output") {
			if (Array.isArray(item.output)) {
				if (item.output.some(p => p?.type === "input_image")) {
					if (i < oaImageCutoff) {
						item.output = item.output.map(p => p?.type === "input_image" ? { type: "input_text", text: AI_PROMPTS.omittedImage } : p);
						invalidateItemMetrics(item);
					} else {
						oaCurImages.push({ field: "output", item });
					}
				}
				if (i < oaToolCutoff && item.output.some(p => p?.type === "input_text" && needsFoldText(p, p.text))) {
					item.output = item.output.map(p => p?.type === "input_text" ? { type: "input_text", text: foldToolTextForHistory(p.text, budget, store) } : p);
					invalidateItemMetrics(item);
				} else if (i >= oaImageCutoff) {
					oaCurTurnTools.push(item);
				}
			} else if (i < oaToolCutoff && needsFoldText(item, item.output, 10)) {
				item.output = foldToolTextForHistory(item.output, budget, store);
				invalidateItemMetrics(item);
			} else if (i >= oaImageCutoff) {
				oaCurTurnTools.push(item);
			}
		}
	}
	for (let i = 0; i < oaCurTurnTools.length - keepInTurnTools; i++) {
		const item = oaCurTurnTools[i];
		if (Array.isArray(item.output)) {
			if (item.output.some(p => p?.type === "input_text" && needsFoldText(p, p.text))) {
				item.output = item.output.map(p => p?.type === "input_text" ? { type: "input_text", text: foldToolTextForHistory(p.text, budget, store) } : p);
				invalidateItemMetrics(item);
			}
		} else if (needsFoldText(item, item.output, 10)) {
			item.output = foldToolTextForHistory(item.output, budget, store);
			invalidateItemMetrics(item);
		}
	}
	for (let i = 0; i < oaCurImages.length - MAX_IN_TURN_IMAGES; i++) {
		const entry = oaCurImages[i];
		entry.item[entry.field] = entry.item[entry.field].map(p => p?.type === "input_image" ? { type: "input_text", text: AI_PROMPTS.omittedImage } : p);
		invalidateItemMetrics(entry.item);
	}
	const an = session.anthropicMessages;
	const anUserIdx = findUserTurnIndices(an);
	const anImageCutoff = anUserIdx.length > 1 ? anUserIdx[anUserIdx.length - 1] : 0;
	const anToolCutoff = keepRecentTurns <= 0
		? anImageCutoff
		: (anUserIdx.length > keepRecentTurns ? anUserIdx[anUserIdx.length - keepRecentTurns] : 0);
	const anCurImageBlocks = [];
	const anCurTurnToolBlocks = [];
	for (let i = 0; i < an.length; i++) {
		const msg = an[i];
		if (!msg || !Array.isArray(msg.content)) continue;
		if (i < anImageCutoff && msg.role === "user" && msg.content.some(p => p?.type === "image")) {
			msg.content = msg.content.map(p => p?.type === "image" ? { type: "text", text: AI_PROMPTS.omittedImage } : p);
			invalidateItemMetrics(msg);
		}
		for (const block of msg.content) {
			if (!block || block.type !== "tool_result" || !Array.isArray(block.content)) continue;
			if (block.content.some(p => p?.type === "image")) {
				if (i < anImageCutoff) {
					block.content = block.content.map(p => p?.type === "image" ? { type: "text", text: AI_PROMPTS.omittedImage } : p);
					invalidateItemMetrics(msg);
					invalidateItemMetrics(block);
				} else {
					anCurImageBlocks.push({ msg, block });
				}
			}
			if (i < anToolCutoff && block.content.some(p => p?.type === "text" && needsFoldText(p, p.text))) {
				block.content = block.content.map(p => p?.type === "text" ? { type: "text", text: foldToolTextForHistory(p.text, budget, store) } : p);
				invalidateItemMetrics(msg);
				invalidateItemMetrics(block);
			} else if (i >= anImageCutoff) {
				anCurTurnToolBlocks.push({ msg, block });
			}
		}
	}
	for (let i = 0; i < anCurTurnToolBlocks.length - keepInTurnTools; i++) {
		const { msg, block } = anCurTurnToolBlocks[i];
		if (block.content.some(p => p?.type === "text" && needsFoldText(p, p.text))) {
			block.content = block.content.map(p => p?.type === "text" ? { type: "text", text: foldToolTextForHistory(p.text, budget, store) } : p);
			invalidateItemMetrics(msg);
			invalidateItemMetrics(block);
		}
	}
	for (let i = 0; i < anCurImageBlocks.length - MAX_IN_TURN_IMAGES; i++) {
		const { msg, block } = anCurImageBlocks[i];
		block.content = block.content.map(p => p?.type === "image" ? { type: "text", text: AI_PROMPTS.omittedImage } : p);
		invalidateItemMetrics(msg);
		invalidateItemMetrics(block);
	}
}

function measurePayloadItemTokens(item) {
	if (!item || typeof item !== "object") return estimateTokens(String(item || ""));
	if (typeof item._estTokens === "number" && item._estTokens >= 0) return item._estTokens;
	let total = 0;
	if (item.type === "image" || item.type === "input_image") {
		total = 1000;
	} else if (item.type === "function_result" && Array.isArray(item.result)) {
		total = estimatePayloadTokens(item.result);
	} else if (item.role === "user" && Array.isArray(item.content)) {
		total = estimatePayloadTokens(item.content);
	} else if (item.type === "tool_result" && Array.isArray(item.content)) {
		total = estimatePayloadTokens(item.content);
	} else if (typeof item.text === "string") {
		total = estimateTokens(item.text);
	} else if (item.type === "function_call_output" && Array.isArray(item.output)) {
		total = estimatePayloadTokens(item.output) + 10;
	} else if (typeof item.output === "string") {
		total = estimateTokens(item.output) + 10;
	} else if (typeof item.content === "string") {
		total = estimateTokens(item.content) + 6;
	} else {
		try { total = estimateTokens(JSON.stringify(item)); } catch {}
	}
	setHiddenMetric(item, "_estTokens", total);
	return total;
}

function estimatePayloadTokens(payload) {
	if (!payload) return 0;
	if (typeof payload === "string") return estimateTokens(payload);
	if (Array.isArray(payload)) {
		const len = payload.length;
		if (len === 0) {
			if (payload._tokLen) {
				setHiddenMetric(payload, "_tokSum", 0);
				setHiddenMetric(payload, "_tokLen", 0);
				setHiddenMetric(payload, "_tokVer", itemMetricsVersion);
				setHiddenMetric(payload, "_tokLast", null);
			}
			return 0;
		}
		const prevLen = payload._tokLen || 0;
		if (payload._tokVer === itemMetricsVersion && prevLen <= len && (prevLen === 0 || payload[prevLen - 1] === payload._tokLast)) {
			if (prevLen === len) return payload._tokSum;
			let total = payload._tokSum || 0;
			for (let i = prevLen; i < len; i++) total += measurePayloadItemTokens(payload[i]);
			setHiddenMetric(payload, "_tokSum", total);
			setHiddenMetric(payload, "_tokLen", len);
			setHiddenMetric(payload, "_tokLast", payload[len - 1]);
			return total;
		}
		let total = 0;
		for (let i = 0; i < len; i++) {
			total += measurePayloadItemTokens(payload[i]);
		}
		setHiddenMetric(payload, "_tokSum", total);
		setHiddenMetric(payload, "_tokLen", len);
		setHiddenMetric(payload, "_tokVer", itemMetricsVersion);
		setHiddenMetric(payload, "_tokLast", payload[len - 1]);
		return total;
	}
	if (typeof payload === "object") {
		return measurePayloadItemTokens(payload);
	}
	try { return estimateTokens(JSON.stringify(payload)); } catch { return 0; }
}

function estimateSessionTokens(session, protocol, systemPrompt, tools, pendingInput = null, applyScale = true) {
	const scale = applyScale && Number.isFinite(session?.tokenScale) && session.tokenScale > 0 ? session.tokenScale : 1;
	const baseSys = estimateSystemPromptTokens(systemPrompt) + getCachedToolSchemas(tools).tokens;
	const pending = pendingInput ? estimatePayloadTokens(pendingInput) : 0;
	if (protocol === "openai") return (baseSys + estimatePayloadTokens(session.openaiInput) + pending) * scale;
	if (protocol === "anthropic") return (baseSys + estimatePayloadTokens(session.anthropicMessages) + pending) * scale;
	if (session.geminiInteractionId) {
		return (session.geminiEstTokens || 0) + pending * scale;
	}
	return (baseSys + pending) * scale;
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
	} catch (err) {
		if (err?.name === "AbortError" || signal?.aborted) throw err;
	}
	const fallbackRecords = activeTurn ? [...session.transcript.slice(-11), activeTurn] : session.transcript.slice(-12);
	session.summary = (nextSummary || AI_PROMPTS.buildFallbackSummary(session.summary, fallbackRecords)).slice(0, 4500);
	session.geminiInteractionId = "";
	session.geminiEstTokens = 0;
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

function stripSessionImages(session, geminiInput, note = AI_PROMPTS.unsupportedVision) {
	for (const item of session.openaiInput) {
		if (item?.role === "user" && Array.isArray(item.content)) {
			item.content = item.content.map(part => part?.type === "input_image" ? { type: "input_text", text: note } : part);
			invalidateItemMetrics(item);
		} else if (item?.type === "function_call_output" && Array.isArray(item.output)) {
			item.output = item.output.map(part => part?.type === "input_image" ? { type: "input_text", text: note } : part);
			invalidateItemMetrics(item);
		}
	}
	for (const msg of session.anthropicMessages) {
		if (!Array.isArray(msg?.content)) continue;
		msg.content = msg.content.map(block => {
			if (block?.type === "image") return { type: "text", text: note };
			if (block?.type === "tool_result" && Array.isArray(block.content)) {
				return { ...block, content: block.content.map(part => part?.type === "image" ? { type: "text", text: note } : part) };
			}
			return block;
		});
		invalidateItemMetrics(msg);
	}
	if (Array.isArray(geminiInput)) {
		return geminiInput.map(item => {
			if (item?.type === "image") return { type: "text", text: note };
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
	const lineOffsets = new Int32Array(lines.length + 1);
	let cursor = 0;
	for (let idx = 0; idx < lines.length; idx++) {
		lineOffsets[idx] = cursor;
		cursor += lines[idx].length + 1;
	}
	lineOffsets[lines.length] = text.length;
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
			const closed = i < lines.length;
			if (closed) i++;
			const content = codeLines.join("\n");
			blocks.push({ key: `pre:${content}`, type: "pre", content, endOffset: lineOffsets[i], closed });
			continue;
		}
		if (/^[-*_]{3,}$/.test(trimmed)) {
			i++;
			blocks.push({ key: "hr", type: "hr", endOffset: lineOffsets[i], closed: true });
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
			blocks.push({ key: `table:${rawLines.join("\n")}`, type: "table", headers, rows, endOffset: lineOffsets[i], closed: i < lines.length });
			continue;
		}
		const heading = trimmed.match(/^#{1,4}\s+(.+)$/);
		if (heading) {
			i++;
			blocks.push({ key: `h4:${heading[1]}`, type: "h4", text: heading[1], endOffset: lineOffsets[i], closed: i < lines.length });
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
			blocks.push({ key: `${tag}:${items.join("\n")}`, type: tag, items, endOffset: lineOffsets[i], closed: i < lines.length });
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
			blocks.push({ key: `p:${paraLines.join("\n")}`, type: "p", lines: paraLines, endOffset: lineOffsets[i], closed: i < lines.length });
		} else {
			const lineText = lines[i];
			i++;
			blocks.push({ key: `p:${lineText}`, type: "p", lines: [lineText], endOffset: lineOffsets[i], closed: i < lines.length });
		}
	}
	return blocks;
}

function buildMarkdownListItem(item) {
	const li = document.createElement("li");
	appendInlineMarkdown(li, item);
	return li;
}

function buildMarkdownTableRow(row, colCount) {
	const tr = document.createElement("tr");
	for (let c = 0; c < colCount; c++) {
		const td = document.createElement("td");
		appendInlineMarkdown(td, row[c] || "");
		tr.append(td);
	}
	return tr;
}

function sameStringArray(a, b) {
	if (!Array.isArray(a) || !Array.isArray(b) || a.length !== b.length) return false;
	for (let i = 0; i < a.length; i++) {
		if (a[i] !== b[i]) return false;
	}
	return true;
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
		const frag = document.createDocumentFragment();
		for (const item of blk.items) frag.append(buildMarkdownListItem(item));
		list.append(frag);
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
		const frag = document.createDocumentFragment();
		for (const row of blk.rows) frag.append(buildMarkdownTableRow(row, blk.headers.length));
		tbody.append(frag);
		table.append(tbody);
		const wrap = document.createElement("div");
		wrap.className = "ai-table-wrap";
		wrap.append(table);
		return wrap;
	}
	const p = document.createElement("p");
	blk.lines.forEach((line, idx) => {
		if (idx > 0) p.append(document.createElement("br"));
		appendInlineMarkdown(p, line);
	});
	return p;
}

function canAppendInlineMarkdownSuffix(prevText, nextText, suffix) {
	if (!suffix || suffix.includes("\n")) return false;
	if (!/[*`]/.test(suffix)) return true;
	const pattern = /(\*\*([^*\n]+)\*\*|`([^`\n]+)`)/g;
	for (const match of nextText.matchAll(pattern)) {
		if (match.index + match[0].length > prevText.length) return false;
	}
	return true;
}

function appendInlineDelta(el, prevText, nextText) {
	if (prevText === nextText) return;
	if (nextText.startsWith(prevText)) {
		const suffix = nextText.slice(prevText.length);
		if (canAppendInlineMarkdownSuffix(prevText, nextText, suffix)) {
			if (el.lastChild?.nodeType === 3) el.lastChild.appendData(suffix);
			else el.append(document.createTextNode(suffix));
			return;
		}
	}
	el.replaceChildren();
	appendInlineMarkdown(el, nextText);
}

function splitMarkdownTableCells(row) {
	return row.trim().replace(/^\|/, "").replace(/\|$/, "").split("|").map(c => c.trim());
}

function matchMarkdownListLine(tag, line) {
	const t = line.trim();
	return tag === "ul" ? t.match(/^[-*•]\s+(.+)$/) : t.match(/^\d+[.)、]\s*(.+)$/);
}

function canBeMarkdownListPrefix(tag, line) {
	const t = line.trimStart();
	if (!t) return true;
	return tag === "ul" ? /^[-*•]\s*$/.test(t) : /^\d+(?:[.)、]\s*)?$/.test(t);
}

function patchMarkdownBlockInPlace(node, prevBlk, nextBlk) {
	if (!node || !prevBlk || !nextBlk || prevBlk.type !== nextBlk.type) return false;
	if (nextBlk.type === "p") {
		if (node.tagName !== "P") return false;
		const prevLines = prevBlk.lines;
		const nextLines = nextBlk.lines;
		if (!Array.isArray(prevLines) || !Array.isArray(nextLines) || !prevLines.length || nextLines.length < prevLines.length) return false;
		const fixedCount = prevLines.length - 1;
		for (let idx = 0; idx < fixedCount; idx++) {
			if (prevLines[idx] !== nextLines[idx]) return false;
		}
		let brCount = 0;
		let lastBr = null;
		for (let child = node.firstChild; child; child = child.nextSibling) {
			if (child.nodeType === 1 && child.tagName === "BR") {
				brCount++;
				lastBr = child;
			}
		}
		if (brCount !== fixedCount) return false;
		const prevLast = prevLines[fixedCount];
		const nextLast = nextLines[fixedCount];
		if (prevLast !== nextLast) {
			const suffix = nextLast.startsWith(prevLast) ? nextLast.slice(prevLast.length) : "";
			if (canAppendInlineMarkdownSuffix(prevLast, nextLast, suffix)) {
				if (node.lastChild?.nodeType === 3) node.lastChild.appendData(suffix);
				else node.append(document.createTextNode(suffix));
			} else {
				let cur = lastBr ? lastBr.nextSibling : node.firstChild;
				while (cur) {
					const next = cur.nextSibling;
					cur.remove();
					cur = next;
				}
				appendInlineMarkdown(node, nextLast);
			}
		}
		if (nextLines.length > prevLines.length) {
			const frag = document.createDocumentFragment();
			for (let idx = prevLines.length; idx < nextLines.length; idx++) {
				frag.append(document.createElement("br"));
				appendInlineMarkdown(frag, nextLines[idx]);
			}
			node.append(frag);
		}
		return true;
	}
	if (nextBlk.type === "pre") {
		const codeEl = node.tagName === "PRE" ? node.firstElementChild : null;
		if (codeEl?.tagName !== "CODE") return false;
		const prevText = prevBlk.content;
		const nextText = nextBlk.content;
		if (nextText.startsWith(prevText)) {
			const suffix = nextText.slice(prevText.length);
			if (suffix) {
				if (codeEl.firstChild?.nodeType === 3) codeEl.firstChild.appendData(suffix);
				else codeEl.append(document.createTextNode(suffix));
			}
			return true;
		}
		if (prevText === `${nextText}\n` || prevText === `${nextText}\r\n` || prevText === `${nextText}\r`) {
			const textNode = codeEl.firstChild;
			if (textNode?.nodeType === 3 && codeEl.childNodes.length === 1 && textNode.data === prevText) {
				textNode.deleteData(nextText.length, prevText.length - nextText.length);
				return true;
			}
			return false;
		}
		if (prevText.endsWith("\r") && nextText.startsWith(`${prevText.slice(0, -1)}\n`)) {
			const textNode = codeEl.firstChild;
			if (textNode?.nodeType === 3 && codeEl.childNodes.length === 1 && textNode.data === prevText) {
				textNode.replaceData(prevText.length - 1, 1, "\n");
				const suffix = nextText.slice(prevText.length);
				if (suffix) textNode.appendData(suffix);
				return true;
			}
		}
		return false;
	}
	if (nextBlk.type === "table") {
		const tableNode = node.classList?.contains("ai-table-wrap") ? node.firstElementChild : node;
		if (tableNode?.tagName !== "TABLE" || !sameStringArray(prevBlk.headers, nextBlk.headers)) return false;
		const tbody = tableNode.tBodies?.[0];
		const prevRows = prevBlk.rows;
		const nextRows = nextBlk.rows;
		if (!tbody || tbody.rows.length !== prevRows.length || nextRows.length < prevRows.length) return false;
		const fixedCount = Math.max(0, prevRows.length - 1);
		for (let r = 0; r < fixedCount; r++) {
			if (!sameStringArray(prevRows[r], nextRows[r])) return false;
		}
		const colCount = nextBlk.headers.length;
		if (prevRows.length > 0) {
			const lastIdx = prevRows.length - 1;
			if (!sameStringArray(prevRows[lastIdx], nextRows[lastIdx])) {
				const tr = tbody.rows[lastIdx];
				if (!tr || tr.cells.length !== colCount) return false;
				const prevRow = prevRows[lastIdx];
				const nextRow = nextRows[lastIdx];
				for (let c = 0; c < colCount; c++) {
					const prevCell = prevRow[c] || "";
					const nextCell = nextRow[c] || "";
					if (prevCell !== nextCell) appendInlineDelta(tr.cells[c], prevCell, nextCell);
				}
			}
		}
		if (nextRows.length > prevRows.length) {
			const frag = document.createDocumentFragment();
			for (let r = prevRows.length; r < nextRows.length; r++) {
				frag.append(buildMarkdownTableRow(nextRows[r], colCount));
			}
			tbody.append(frag);
		}
		return true;
	}
	if (nextBlk.type === "ul" || nextBlk.type === "ol") {
		if (node.tagName !== nextBlk.type.toUpperCase()) return false;
		const prevItems = prevBlk.items;
		const nextItems = nextBlk.items;
		if (node.children.length !== prevItems.length || nextItems.length < prevItems.length) return false;
		const fixedCount = Math.max(0, prevItems.length - 1);
		for (let idx = 0; idx < fixedCount; idx++) {
			if (prevItems[idx] !== nextItems[idx]) return false;
		}
		if (prevItems.length > 0) {
			const lastIdx = prevItems.length - 1;
			if (prevItems[lastIdx] !== nextItems[lastIdx]) {
				const li = node.children[lastIdx];
				if (!li) return false;
				appendInlineDelta(li, prevItems[lastIdx], nextItems[lastIdx]);
			}
		}
		if (nextItems.length > prevItems.length) {
			const frag = document.createDocumentFragment();
			for (let idx = prevItems.length; idx < nextItems.length; idx++) {
				frag.append(buildMarkdownListItem(nextItems[idx]));
			}
			node.append(frag);
		}
		return true;
	}
	return false;
}

function createMarkdownStreamRenderer(container) {
	let prevKeys = [];
	let prevTailBlocks = [];
	let committedCount = 0;
	let tailBuffer = "";
	let lastLength = 0;
	let lastHeadSig = "";
	let lastTailSig = "";
	let pendingCR = false;
	let openFence = null;
	let openTable = null;
	let openList = null;
	const hasClosingFenceLine = (prefixLine, delta) => {
		if (!delta.includes("`") && !prefixLine.includes("`")) return false;
		const combined = (prefixLine + delta).replace(/\r\n?/g, "\n");
		const lines = combined.split("\n");
		for (let i = 0; i < lines.length; i++) {
			if (lines[i].trimStart().startsWith("```")) return true;
		}
		return false;
	};
	const flushOpenFenceToBuffer = () => {
		if (!openFence) return;
		const appended = openFence.appendedDelta.length ? openFence.appendedDelta.join("") : "";
		const rawAdded = appended + openFence.deferredTrail;
		if (rawAdded) tailBuffer += rawAdded;
		if (appended) {
			const targetBlk = prevTailBlocks[openFence.blockIndex];
			if (targetBlk?.type === "pre") {
				targetBlk.content += appended;
				prevKeys[committedCount + openFence.blockIndex] = `pre:${targetBlk.content}`;
			}
			openFence.appendedDelta.length = 0;
		}
		openFence.deferredTrail = "";
		openFence = null;
	};
	const flushOpenTableToBuffer = () => {
		if (!openTable) return;
		const rawAdded = openTable.appendedDelta.length ? openTable.appendedDelta.join("") : "";
		if (rawAdded) tailBuffer += rawAdded;
		const targetBlk = prevTailBlocks[openTable.blockIndex];
		if (targetBlk?.type === "table") {
			targetBlk.rows = openTable.rows;
			prevKeys[committedCount + openTable.blockIndex] = `table-stream:${openTable.rows.length}:${openTable.tailRawLine}`;
		}
		openTable = null;
	};
	const flushOpenListToBuffer = () => {
		if (!openList) return;
		const rawAdded = openList.appendedDelta.length ? openList.appendedDelta.join("") : "";
		if (rawAdded) tailBuffer += rawAdded;
		const targetBlk = prevTailBlocks[openList.blockIndex];
		if (targetBlk && (targetBlk.type === "ul" || targetBlk.type === "ol")) {
			targetBlk.items = openList.items;
			prevKeys[committedCount + openList.blockIndex] = `${targetBlk.type}:${openList.items.join("\n")}`;
		}
		openList = null;
	};
	const flushAllOpenStreams = () => {
		flushOpenFenceToBuffer();
		flushOpenTableToBuffer();
		flushOpenListToBuffer();
	};
	const tryFastTableDelta = delta => {
		if (!openTable || !openTable.tbody.isConnected || delta.includes("\r")) return false;
		const parts = delta.split("\n");
		let simAtStart = openTable.atLineStart;
		let simLine = openTable.tailRawLine;
		for (let i = 0; i < parts.length; i++) {
			const seg = parts[i];
			const ended = i < parts.length - 1;
			simLine = simAtStart ? seg : (simLine + seg);
			if (ended) {
				if (!simLine.trim().includes("|")) return false;
				simLine = "";
				simAtStart = true;
			} else if (seg.length > 0) {
				simAtStart = false;
				const trimmed = simLine.trim();
				if (trimmed && !trimmed.includes("|")) return false;
			}
		}
		const tbody = openTable.tbody;
		const colCount = openTable.colCount;
		const updateActiveRow = (cells, isNew) => {
			if (isNew) {
				tbody.append(buildMarkdownTableRow(cells, colCount));
				openTable.rows.push(cells);
				openTable.activeRow = tbody.lastElementChild;
				openTable.activeCells = cells;
				return;
			}
			const tr = openTable.activeRow;
			const prevCells = openTable.activeCells;
			if (!tr || tr.cells.length !== colCount) return;
			for (let c = 0; c < colCount; c++) {
				const prevVal = prevCells[c] || "";
				const nextVal = cells[c] || "";
				if (prevVal !== nextVal) appendInlineDelta(tr.cells[c], prevVal, nextVal);
			}
			openTable.rows[openTable.rows.length - 1] = cells;
			openTable.activeCells = cells;
		};
		for (let i = 0; i < parts.length; i++) {
			const seg = parts[i];
			const ended = i < parts.length - 1;
			if (openTable.atLineStart) {
				openTable.tailRawLine = seg;
				if (seg.includes("|")) {
					openTable.atLineStart = false;
					updateActiveRow(splitMarkdownTableCells(openTable.tailRawLine), true);
				} else if (seg.length > 0) {
					openTable.atLineStart = false;
					openTable.pendingNoPipe = true;
				}
			} else {
				openTable.tailRawLine += seg;
				if (openTable.pendingNoPipe) {
					if (openTable.tailRawLine.includes("|")) {
						openTable.pendingNoPipe = false;
						updateActiveRow(splitMarkdownTableCells(openTable.tailRawLine), true);
					}
				} else if (seg.length > 0) {
					updateActiveRow(splitMarkdownTableCells(openTable.tailRawLine), false);
				}
			}
			if (ended) {
				openTable.stableRows = openTable.rows.length;
				openTable.activeRow = null;
				openTable.activeCells = null;
				openTable.tailRawLine = "";
				openTable.atLineStart = true;
				openTable.pendingNoPipe = false;
			}
		}
		openTable.appendedDelta.push(delta);
		return true;
	};
	const tryFastListDelta = delta => {
		if (!openList || !openList.listEl.isConnected || delta.includes("\r")) return false;
		const parts = delta.split("\n");
		let simAtStart = openList.atLineStart;
		let simLine = openList.tailRawLine;
		for (let i = 0; i < parts.length; i++) {
			const seg = parts[i];
			const ended = i < parts.length - 1;
			simLine = simAtStart ? seg : (simLine + seg);
			if (ended) {
				if (!matchMarkdownListLine(openList.tag, simLine)) return false;
				simLine = "";
				simAtStart = true;
			} else if (seg.length > 0) {
				simAtStart = false;
				if (!matchMarkdownListLine(openList.tag, simLine) && !canBeMarkdownListPrefix(openList.tag, simLine)) return false;
			}
		}
		const listEl = openList.listEl;
		for (let i = 0; i < parts.length; i++) {
			const seg = parts[i];
			const ended = i < parts.length - 1;
			if (openList.atLineStart) {
				openList.tailRawLine = seg;
				const m = matchMarkdownListLine(openList.tag, openList.tailRawLine);
				if (m) {
					openList.atLineStart = false;
					openList.pendingLine = false;
					listEl.append(buildMarkdownListItem(m[1]));
					openList.items.push(m[1]);
					openList.activeNode = listEl.lastElementChild;
					openList.activeText = m[1];
				} else if (seg.length > 0) {
					openList.atLineStart = false;
					openList.pendingLine = true;
				}
			} else {
				openList.tailRawLine += seg;
				if (openList.pendingLine) {
					const m = matchMarkdownListLine(openList.tag, openList.tailRawLine);
					if (m) {
						openList.pendingLine = false;
						listEl.append(buildMarkdownListItem(m[1]));
						openList.items.push(m[1]);
						openList.activeNode = listEl.lastElementChild;
						openList.activeText = m[1];
					}
				} else if (seg.length > 0) {
					const m = matchMarkdownListLine(openList.tag, openList.tailRawLine);
					if (m && openList.activeNode) {
						appendInlineDelta(openList.activeNode, openList.activeText, m[1]);
						openList.items[openList.items.length - 1] = m[1];
						openList.activeText = m[1];
					}
				}
			}
			if (ended) {
				openList.stableItems = openList.items.length;
				openList.activeNode = null;
				openList.activeText = "";
				openList.tailRawLine = "";
				openList.atLineStart = true;
				openList.pendingLine = false;
			}
		}
		openList.appendedDelta.push(delta);
		return true;
	};
	const resetAll = () => {
		if (container.childNodes.length) container.replaceChildren();
		prevKeys = [];
		prevTailBlocks = [];
		committedCount = 0;
		tailBuffer = "";
		lastLength = 0;
		lastHeadSig = "";
		lastTailSig = "";
		pendingCR = false;
		openFence = null;
		openTable = null;
		openList = null;
	};
	const renderTail = (allowFastStream = true) => {
		if (!committedCount && !tailBuffer.trim()) {
			if (prevKeys.length) {
				container.replaceChildren();
				prevKeys = [];
				prevTailBlocks = [];
			}
			return;
		}
		const tailBlocks = splitMarkdownBlocks(tailBuffer);
		let tailPrefix = 0;
		const existingTailLen = prevKeys.length - committedCount;
		while (tailPrefix < existingTailLen && tailPrefix < tailBlocks.length && prevKeys[committedCount + tailPrefix] === tailBlocks[tailPrefix].key) {
			tailPrefix++;
		}
		const keepTotal = committedCount + tailPrefix;
		const canPatchTailInPlace = existingTailLen > 0
			&& tailPrefix === existingTailLen - 1
			&& tailBlocks.length >= existingTailLen
			&& container.childNodes.length === committedCount + existingTailLen
			&& patchMarkdownBlockInPlace(container.lastChild, prevTailBlocks[tailPrefix], tailBlocks[tailPrefix]);
		if (canPatchTailInPlace) {
			prevKeys[keepTotal] = tailBlocks[tailPrefix].key;
			if (tailBlocks.length > existingTailLen) {
				const frag = document.createDocumentFragment();
				for (let i = existingTailLen; i < tailBlocks.length; i++) {
					frag.append(buildMarkdownBlockNode(tailBlocks[i]));
					prevKeys.push(tailBlocks[i].key);
				}
				container.append(frag);
			}
			prevTailBlocks = tailBlocks;
		} else {
			while (container.childNodes.length > keepTotal) container.lastChild.remove();
			const frag = document.createDocumentFragment();
			for (let i = tailPrefix; i < tailBlocks.length; i++) {
				frag.append(buildMarkdownBlockNode(tailBlocks[i]));
			}
			container.append(frag);
			prevKeys.length = committedCount;
			for (let i = 0; i < tailBlocks.length; i++) prevKeys.push(tailBlocks[i].key);
			prevTailBlocks = tailBlocks;
		}
		if (tailBlocks.length > 2) {
			let advance = 0;
			for (let i = 0; i < tailBlocks.length - 2; i++) {
				if (!tailBlocks[i].closed) break;
				advance = i + 1;
			}
			if (advance > 0) {
				const endRel = tailBlocks[advance - 1].endOffset;
				if (endRel > 0 && endRel <= tailBuffer.length) {
					tailBuffer = tailBuffer.slice(endRel);
					committedCount += advance;
					prevTailBlocks = tailBlocks.slice(advance);
				}
			}
		}
		if (!allowFastStream) return;
		const lastIdx = prevTailBlocks.length - 1;
		const lastBlk = lastIdx >= 0 ? prevTailBlocks[lastIdx] : null;
		if (lastBlk?.type === "pre" && !lastBlk.closed && tailBuffer.includes("\n")) {
			const codeEl = container.lastChild?.tagName === "PRE" ? container.lastChild.firstElementChild : null;
			if (codeEl?.tagName === "CODE") {
				let textNode = codeEl.firstChild;
				if (!textNode || textNode.nodeType !== 3) {
					textNode = document.createTextNode(codeEl.textContent || "");
					codeEl.replaceChildren(textNode);
				}
				const nl = tailBuffer.lastIndexOf("\n");
				openFence = {
					codeEl,
					textNode,
					tailLine: nl >= 0 ? tailBuffer.slice(nl + 1) : "",
					blockIndex: lastIdx,
					appendedDelta: [],
					deferredTrail: "",
				};
			}
		} else if (lastBlk?.type === "table" && !lastBlk.closed) {
			const tableNode = container.lastChild?.classList?.contains("ai-table-wrap") ? container.lastChild.firstElementChild : null;
			const tbody = tableNode?.tBodies?.[0] || null;
			if (tbody && tbody.rows.length === lastBlk.rows.length) {
				const endsNL = tailBuffer.endsWith("\n");
				const nl = tailBuffer.lastIndexOf("\n");
				const tailRawLine = endsNL ? "" : (nl >= 0 ? tailBuffer.slice(nl + 1) : tailBuffer);
				const hasActive = !endsNL && lastBlk.rows.length > 0 && tailRawLine.includes("|");
				if (endsNL || hasActive) {
					openTable = {
						tbody,
						colCount: lastBlk.headers.length,
						rows: lastBlk.rows.slice(),
						stableRows: hasActive ? lastBlk.rows.length - 1 : lastBlk.rows.length,
						activeRow: hasActive ? tbody.lastElementChild : null,
						activeCells: hasActive ? lastBlk.rows[lastBlk.rows.length - 1] : null,
						tailRawLine,
						atLineStart: endsNL,
						pendingNoPipe: false,
						blockIndex: lastIdx,
						appendedDelta: [],
					};
				}
			}
		} else if ((lastBlk?.type === "ul" || lastBlk?.type === "ol") && !lastBlk.closed) {
			const listEl = container.lastChild;
			if (listEl && listEl.tagName === lastBlk.type.toUpperCase() && listEl.children.length === lastBlk.items.length) {
				const endsNL = tailBuffer.endsWith("\n");
				const nl = tailBuffer.lastIndexOf("\n");
				const tailRawLine = endsNL ? "" : (nl >= 0 ? tailBuffer.slice(nl + 1) : tailBuffer);
				const hasActive = !endsNL && lastBlk.items.length > 0 && Boolean(matchMarkdownListLine(lastBlk.type, tailRawLine));
				if (endsNL || hasActive) {
					openList = {
						listEl,
						tag: lastBlk.type,
						items: lastBlk.items.slice(),
						stableItems: hasActive ? lastBlk.items.length - 1 : lastBlk.items.length,
						activeNode: hasActive ? listEl.lastElementChild : null,
						activeText: hasActive ? lastBlk.items[lastBlk.items.length - 1] : "",
						tailRawLine,
						atLineStart: endsNL,
						pendingLine: false,
						blockIndex: lastIdx,
						appendedDelta: [],
					};
				}
			}
		}
	};
	return {
		update(raw) {
			const str = String(raw || "");
			if (!str) {
				resetAll();
				return;
			}
			const incremental = lastLength > 0
				&& str.length >= lastLength
				&& str.startsWith(lastHeadSig)
				&& str.slice(Math.max(0, lastLength - 32), lastLength) === lastTailSig;
			if (incremental) {
				if (str.length === lastLength) return;
				let delta = str.slice(lastLength);
				let crJoined = false;
				if (pendingCR) {
					if (delta.charCodeAt(0) === 10) {
						crJoined = true;
						delta = delta.slice(1);
					}
					pendingCR = false;
				}
				if (delta.includes("\r")) {
					pendingCR = delta.charCodeAt(delta.length - 1) === 13;
					delta = delta.replace(/\r\n/g, "\n");
				}
				if (openFence && crJoined && openFence.deferredTrail === "\r") {
					openFence.deferredTrail = "\n";
					openFence.tailLine = "";
					crJoined = false;
				}
				if (openFence && !crJoined && openFence.textNode.isConnected && !hasClosingFenceLine(openFence.tailLine, delta)) {
					if (delta) {
						const piece = openFence.deferredTrail + delta;
						let toAppend = piece;
						let nextTrail = "";
						if (piece.length > 0) {
							const lastCode = piece.charCodeAt(piece.length - 1);
							if (lastCode === 10 || lastCode === 13) {
								toAppend = piece.slice(0, -1);
								nextTrail = piece.slice(-1);
							}
						}
						if (toAppend) {
							openFence.textNode.appendData(toAppend);
							openFence.appendedDelta.push(toAppend);
						}
						openFence.deferredTrail = nextTrail;
						const combinedTail = openFence.tailLine + piece;
						const nl = combinedTail.lastIndexOf("\n");
						openFence.tailLine = nl >= 0 ? combinedTail.slice(nl + 1) : combinedTail;
					}
					lastLength = str.length;
					lastHeadSig = str.slice(0, 32);
					lastTailSig = str.slice(Math.max(0, lastLength - 32), lastLength);
					return;
				}
				if (openTable && !crJoined && !pendingCR && tryFastTableDelta(delta)) {
					lastLength = str.length;
					lastHeadSig = str.slice(0, 32);
					lastTailSig = str.slice(Math.max(0, lastLength - 32), lastLength);
					return;
				}
				if (openList && !crJoined && !pendingCR && tryFastListDelta(delta)) {
					lastLength = str.length;
					lastHeadSig = str.slice(0, 32);
					lastTailSig = str.slice(Math.max(0, lastLength - 32), lastLength);
					return;
				}
				flushAllOpenStreams();
				if (crJoined) tailBuffer = tailBuffer.slice(0, -1) + "\n";
				tailBuffer += delta;
			} else {
				resetAll();
				pendingCR = str.charCodeAt(str.length - 1) === 13;
				tailBuffer = str.includes("\r") ? str.replace(/\r\n/g, "\n") : str;
			}
			lastLength = str.length;
			lastHeadSig = str.slice(0, 32);
			lastTailSig = str.slice(Math.max(0, lastLength - 32), lastLength);
			renderTail(true);
		},
		finish() {
			const hasPending = Boolean(
				openTable?.pendingNoPipe
				|| openList?.pendingLine
				|| openFence?.deferredTrail
				|| pendingCR
			);
			if (!hasPending) return false;
			pendingCR = false;
			flushAllOpenStreams();
			renderTail(false);
			return true;
		},
	};
}

class AssistantController {
	constructor(options) {
		this.options = options;
		this.config = window.ofdgoConfig.defaultIntelligence();
		this.activeTab = "info";
		this.tabStates = new Map();
		this.currentTabId = options.getTab()?.id ?? 0;
		const initial = this.newTabState(true);
		this.tabStates.set(this.currentTabId, initial);
		this.cachedModels = loadCachedModels();
		this.modelLimits = loadCachedModelLimits();
		this.draggingAttRef = "";
		this.metricsHovered = false;
		this.metricsTip = null;
		this.scrollSyncToken = 0;
		this.hydratingConfig = false;
		this._programmaticScroll = false;
		this._programmaticScrollRaf = 0;
		this._programmaticScrollRaf2 = 0;
		this._programmaticScrollTarget = null;
		this.bindPanel();
		window.addEventListener("pagehide", () => {
			for (const ts of this.tabStates.values()) this.clearTabAttachments(ts);
		});
	}

	getModelLimits(profileName, modelId) {
		if (!profileName || !modelId) return null;
		return this.modelLimits.get(profileName)?.get(modelId) || null;
	}

	resolveSessionBudget(profile, session) {
		if (session?.budgetOverride) return computeModelBudget(session.budgetOverride);
		return computeModelBudget(this.getModelLimits(profile?.name, profile?.model));
	}

	newSession() {
		return {
			profileName: "",
			protocol: "",
			endpoint: "",
			model: "",
			geminiInteractionId: "",
			geminiEstTokens: 0,
			openaiInput: [],
			anthropicMessages: [],
			summary: "",
			transcript: [],
			contentStore: createContentStore(),
			tokenScale: 1,
			budgetOverride: null,
		};
	}

	newTabState(visible = false) {
		const pane = document.createElement("div");
		pane.className = "ai-session-pane";
		pane.hidden = !visible;
		if (visible) this.options.messages?.append(pane);
		return {
			session: this.newSession(),
			pane,
			msgEntries: [],
			windowRaf: 0,
			pendingAttachments: [],
			attachments: new Map(),
			messageObjectURLs: new Set(),
			attSeq: 0,
			metricsText: "",
			metricsTitle: "",
			scrollTop: 0,
			autoScroll: true,
			running: false,
			abortController: null,
		};
	}

	clearTabAttachments(ts) {
		if (!ts) return;
		for (const att of ts.pendingAttachments || []) revokeAttachmentThumbURL(att);
		for (const att of ts.attachments?.values?.() || []) revokeAttachmentThumbURL(att);
		if (ts.messageObjectURLs?.size) {
			for (const url of ts.messageObjectURLs) {
				try { URL.revokeObjectURL(url); } catch {}
			}
			ts.messageObjectURLs.clear();
		}
		ts.pendingAttachments = [];
		ts.attachments?.clear?.();
		ts.attSeq = 0;
	}

	getAttachment(ref = "", tabId = this.currentTabId) {
		const ts = this.tabStates.get(tabId) || this.getTabState();
		if (!ts?.attachments?.size) return null;
		const key = String(ref || "").trim();
		let hit = null;
		if (key) {
			hit = ts.attachments.get(key) || null;
		} else {
			for (const att of ts.attachments.values()) hit = att;
		}
		if (hit) {
			ts.attachments.delete(hit.ref);
			ts.attachments.set(hit.ref, hit);
		}
		return hit;
	}

	listAttachments(tabId = this.currentTabId) {
		const ts = this.tabStates.get(tabId) || this.getTabState();
		if (!ts?.attachments?.size) return [];
		return [...ts.attachments.values()];
	}

	archiveAttachments(ts, list) {
		if (!Array.isArray(list) || !list.length) return;
		const keepRefs = new Set(list.map(a => a.ref));
		for (const att of list) {
			ts.attachments.delete(att.ref);
			ts.attachments.set(att.ref, att);
		}
		let totalBytes = 0;
		for (const att of ts.attachments.values()) totalBytes += att.byteLength || att.bytes?.byteLength || 0;
		while (ts.attachments.size > MAX_SESSION_IMAGES || totalBytes > MAX_SESSION_IMAGE_BYTES) {
			const oldestKey = [...ts.attachments.keys()].find(k => !keepRefs.has(k));
			if (!oldestKey) break;
			const old = ts.attachments.get(oldestKey);
			ts.attachments.delete(oldestKey);
			totalBytes -= old?.byteLength || old?.bytes?.byteLength || 0;
		}
	}

	renderAttachments(ts = this.getTabState()) {
		if (this.getTabState() !== ts) return;
		const bar = this.options.attachments;
		if (!bar) return;
		const list = ts.pendingAttachments || [];
		bar.hidden = !list.length;
		if (!list.length) {
			bar.replaceChildren();
			return;
		}
		const canSort = list.length > 1;
		bar.replaceChildren(...list.map(att => {
			const wrap = document.createElement("div");
			wrap.className = "assistant-att-item";
			wrap.dataset.ref = att.ref;
			wrap.draggable = canSort;
			const img = document.createElement("img");
			img.className = "assistant-att-thumb";
			img.src = att.thumbURL;
			img.alt = att.name || "";
			img.draggable = false;
			const del = document.createElement("button");
			del.type = "button";
			del.className = "assistant-att-remove";
			del.title = "移除";
			del.textContent = "×";
			del.draggable = false;
			del.addEventListener("click", () => this.removePendingAttachment(att.ref));
			if (canSort) {
				wrap.addEventListener("dragstart", event => {
					if (event.target === del) {
						event.preventDefault();
						return;
					}
					this.draggingAttRef = att.ref;
					wrap.classList.add("dragging");
					if (event.dataTransfer) {
						event.dataTransfer.effectAllowed = "move";
						event.dataTransfer.setData("application/x-ofdgo-att", att.ref);
					}
				});
				wrap.addEventListener("dragover", event => {
					if (!this.draggingAttRef || this.draggingAttRef === att.ref) return;
					event.preventDefault();
					event.stopPropagation();
					if (event.dataTransfer) event.dataTransfer.dropEffect = "move";
					const curList = ts.pendingAttachments;
					const fromIdx = curList.findIndex(a => a.ref === this.draggingAttRef);
					const toIdx = curList.findIndex(a => a.ref === att.ref);
					if (fromIdx < 0 || toIdx < 0 || fromIdx === toIdx) return;
					const [moved] = curList.splice(fromIdx, 1);
					curList.splice(toIdx, 0, moved);
					const draggingEl = bar.querySelector(".assistant-att-item.dragging");
					if (draggingEl && draggingEl !== wrap) {
						if (fromIdx < toIdx) wrap.after(draggingEl);
						else wrap.before(draggingEl);
					}
				});
				wrap.addEventListener("drop", event => {
					if (!this.draggingAttRef) return;
					event.preventDefault();
					event.stopPropagation();
				});
				wrap.addEventListener("dragend", () => {
					this.draggingAttRef = "";
					wrap.classList.remove("dragging");
				});
			}
			wrap.append(img, del);
			return wrap;
		}));
	}

	removePendingAttachment(ref) {
		const ts = this.getTabState();
		const idx = ts.pendingAttachments.findIndex(a => a.ref === ref);
		if (idx < 0) return;
		const [removed] = ts.pendingAttachments.splice(idx, 1);
		if (removed && !ts.messageObjectURLs?.has(removed.thumbURL)) revokeAttachmentThumbURL(removed);
		this.renderAttachments(ts);
		this.syncSendState();
	}

	async addAttachments(files) {
		const ownerTab = this.options.getTab();
		const ownerTabId = this.currentTabId;
		const ts = this.getTabState(ownerTabId);
		const valid = [...(files || [])].filter(isSupportedImageFile);
		if (!valid.length) return;
		const room = Math.max(0, MAX_PENDING_IMAGES - ts.pendingAttachments.length);
		if (!room) return;
		const isStillActive = () => !ownerTab?.closed && this.currentTabId === ownerTabId && this.tabStates.get(ownerTabId) === ts;
		for (const file of valid.slice(0, room)) {
			if (!isStillActive()) break;
			try {
				const prepared = await prepareAttachmentImage(file);
				if (!isStillActive() || ts.pendingAttachments.length >= MAX_PENDING_IMAGES) {
					revokeAttachmentThumbURL(prepared);
					break;
				}
				const ref = `img_${++ts.attSeq}`;
				ts.pendingAttachments.push({ ...prepared, ref });
			} catch {}
		}
		if (isStillActive()) {
			this.renderAttachments(ts);
			this.syncSendState();
		}
	}

	getTabState(tabId = this.currentTabId) {
		if (!this.tabStates.has(tabId)) this.tabStates.set(tabId, this.newTabState(tabId === this.currentTabId));
		return this.tabStates.get(tabId);
	}

	get running() {
		return this.getTabState().running;
	}

	isTabProtected(tabId) {
		const ts = this.tabStates.get(tabId);
		if (!ts) return false;
		if (ts.running || ts.pendingAttachments?.length || ts.attachments?.size || ts.session?.transcript?.length) return true;
		return (ts.pane?.childElementCount || 0) > 0;
	}

	renameProfile(oldName, newName) {
		for (const ts of this.tabStates.values()) {
			if (ts.session.profileName === oldName) ts.session.profileName = newName;
		}
	}

	scheduleMessageWindow(ts) {
		if (!ts || ts.windowRaf || this.getTabState() !== ts) return;
		ts.windowRaf = requestAnimationFrame(() => {
			ts.windowRaf = 0;
			this.syncMessageWindow(ts);
		});
	}

	syncMessageWindow(ts = this.getTabState()) {
		if (!ts || this.getTabState() !== ts) return;
		const pane = ts.pane;
		const entries = ts.msgEntries;
		if (!pane?.isConnected || pane.clientHeight <= 0 || !entries?.length) return;
		const total = entries.length;
		if (total <= AI_MSG_WINDOW_THRESHOLD) {
			for (let i = 0; i < total; i++) {
				const entry = entries[i];
				if (entry.detached && entry.placeholder?.parentNode === pane) {
					entry.placeholder.replaceWith(entry.node);
					entry.detached = false;
				}
			}
			return;
		}
		const keepStart = Math.max(0, total - AI_MSG_KEEP_RECENT);
		const curScrollTop = pane.scrollTop;
		const viewTop = curScrollTop - AI_MSG_OVERSCAN_PX;
		const viewBottom = curScrollTop + pane.clientHeight + AI_MSG_OVERSCAN_PX;
		const metrics = new Array(keepStart);
		for (let i = 0; i < keepStart; i++) {
			const entry = entries[i];
			const el = entry.detached ? entry.placeholder : entry.node;
			if (!el || el.parentNode !== pane) {
				metrics[i] = null;
				continue;
			}
			const top = el.offsetTop;
			const h = el.offsetHeight;
			metrics[i] = { top, bottom: top + h, h };
		}
		const restoredAbove = [];
		for (let i = 0; i < keepStart; i++) {
			const m = metrics[i];
			if (!m) continue;
			const entry = entries[i];
			const inRange = m.bottom >= viewTop && m.top <= viewBottom;
			if (!inRange && !entry.detached) {
				entry.height = Math.max(24, m.h);
				if (!entry.placeholder) {
					const ph = document.createElement("div");
					ph.className = "ai-msg-placeholder";
					ph.style.flex = "none";
					entry.placeholder = ph;
				}
				entry.placeholder.style.height = `${entry.height}px`;
				entry.node.replaceWith(entry.placeholder);
				entry.detached = true;
			} else if (inRange && entry.detached) {
				const oldH = entry.height || m.h;
				entry.placeholder.replaceWith(entry.node);
				entry.detached = false;
				if (m.top < curScrollTop) restoredAbove.push({ entry, oldH });
			}
		}
		for (let i = keepStart; i < total; i++) {
			const entry = entries[i];
			if (entry.detached && entry.placeholder?.parentNode === pane) {
				entry.placeholder.replaceWith(entry.node);
				entry.detached = false;
			}
		}
		if (restoredAbove.length) {
			let delta = 0;
			for (let i = 0; i < restoredAbove.length; i++) {
				const item = restoredAbove[i];
				const newH = item.entry.node.offsetHeight;
				item.entry.height = newH;
				delta += newH - item.oldH;
			}
			if (Math.abs(delta) >= 1) {
				this.setProgrammaticScroll(pane, Math.max(0, curScrollTop + delta));
				ts.scrollTop = pane.scrollTop;
			}
		}
	}

	setProgrammaticScroll(pane, top) {
		if (!pane) return;
		if (this._programmaticScrollRaf) {
			cancelAnimationFrame(this._programmaticScrollRaf);
			this._programmaticScrollRaf = 0;
		}
		if (this._programmaticScrollRaf2) {
			cancelAnimationFrame(this._programmaticScrollRaf2);
			this._programmaticScrollRaf2 = 0;
		}
		this._programmaticScroll = true;
		pane.scrollTop = top;
		this._programmaticScrollTarget = { pane, top: pane.scrollTop };
		this._programmaticScrollRaf = requestAnimationFrame(() => {
			this._programmaticScrollRaf = 0;
			this._programmaticScrollRaf2 = requestAnimationFrame(() => {
				this._programmaticScrollRaf2 = 0;
				this._programmaticScroll = false;
				this._programmaticScrollTarget = null;
			});
		});
	}

	restorePaneScroll(ts) {
		if (!ts?.pane) return;
		const token = ++this.scrollSyncToken;
		this.switchingScroll = true;
		this.setProgrammaticScroll(ts.pane, ts.autoScroll ? ts.pane.scrollHeight : ts.scrollTop);
		if (ts === this.getTabState() && ts.pane.clientHeight > 0) {
			this.syncMessageWindow(ts);
			if (ts.autoScroll) this.setProgrammaticScroll(ts.pane, ts.pane.scrollHeight);
		}
		requestAnimationFrame(() => {
			if (token !== this.scrollSyncToken) return;
			if (ts === this.getTabState() && ts.pane.clientHeight > 0) {
				this.setProgrammaticScroll(ts.pane, ts.autoScroll ? ts.pane.scrollHeight : ts.scrollTop);
				this.syncMessageWindow(ts);
			}
			this.switchingScroll = false;
		});
	}

	switchTab(tabId) {
		if (tabId === undefined || tabId === null || tabId === this.currentTabId) return;
		const prev = this.getTabState(this.currentTabId);
		if (prev.windowRaf) {
			cancelAnimationFrame(prev.windowRaf);
			prev.windowRaf = 0;
		}
		if (prev.pane.isConnected && prev.pane.clientHeight > 0) prev.scrollTop = prev.pane.scrollTop;
		prev.pane.hidden = true;
		prev.pane.remove();
		this.currentTabId = tabId;
		const next = this.getTabState(tabId);
		next.pane.hidden = false;
		if (next.pane.parentNode !== this.options.messages) this.options.messages?.append(next.pane);
		this.restorePaneScroll(next);
		this.paintStateMetrics(next);
		this.renderAttachments(next);
		this.syncRunningUI();
	}

	migrateTab(fromId, toId) {
		if (fromId === toId || fromId === undefined || toId === undefined) return;
		const src = this.tabStates.get(fromId);
		const wasCurrent = this.currentTabId === fromId;
		if (!src) {
			if (wasCurrent) this.switchTab(toId);
			return;
		}
		this.tabStates.set(fromId, this.newTabState(false));
		const existing = this.tabStates.get(toId);
		if (existing && existing !== src) {
			if (existing.windowRaf) cancelAnimationFrame(existing.windowRaf);
			existing.abortController?.abort();
			this.clearTabAttachments(existing);
			existing.pane?.remove();
		}
		this.tabStates.set(toId, src);
		if (wasCurrent) this.currentTabId = toId;
		const show = wasCurrent || this.currentTabId === toId;
		src.pane.hidden = !show;
		if (show) {
			if (src.pane.parentNode !== this.options.messages) this.options.messages?.append(src.pane);
			this.restorePaneScroll(src);
			this.paintStateMetrics(src);
			this.renderAttachments(src);
			this.syncRunningUI();
		} else {
			src.pane.remove();
		}
	}

	dropTab(tabId) {
		const ts = this.tabStates.get(tabId);
		if (!ts) return;
		if (ts.windowRaf) cancelAnimationFrame(ts.windowRaf);
		ts.abortController?.abort();
		this.clearTabAttachments(ts);
		ts.pane?.remove();
		ts.msgEntries = [];
		this.tabStates.delete(tabId);
		if (this.currentTabId === tabId) {
			const fallbackId = this.options.getTab()?.id ?? 0;
			this.currentTabId = fallbackId;
			const next = this.getTabState(fallbackId);
			next.pane.hidden = false;
			if (next.pane.parentNode !== this.options.messages) this.options.messages?.append(next.pane);
			this.restorePaneScroll(next);
			this.paintStateMetrics(next);
			this.renderAttachments(next);
			this.syncRunningUI();
		}
	}

	ensureMetricsTip() {
		if (!this.metricsTip) {
			const tip = document.createElement("div");
			tip.className = "assistant-metrics-tip";
			tip.setAttribute("role", "tooltip");
			tip.hidden = true;
			document.body.append(tip);
			this.metricsTip = tip;
		}
		return this.metricsTip;
	}

	hideMetricsTip() {
		if (this.metricsTip) this.metricsTip.hidden = true;
	}

	syncMetricsTip(ts = this.getTabState()) {
		const el = this.options.metrics;
		const text = ts?.metricsTitle || "";
		if (!el || el.hidden || !text || (!this.metricsHovered && !el.matches(":hover")) || this.options.panel?.hidden || document.body.hasAttribute("data-hide-meta")) {
			this.hideMetricsTip();
			return;
		}
		const tip = this.ensureMetricsTip();
		tip.textContent = text;
		tip.hidden = false;
		const rect = el.getBoundingClientRect();
		const tipRect = tip.getBoundingClientRect();
		if (!rect.width || !rect.height || !tipRect.width || !tipRect.height) {
			tip.hidden = true;
			return;
		}
		const dpr = window.devicePixelRatio || 1;
		const snap = v => Math.round(v * dpr) / dpr;
		const left = snap(Math.max(8, Math.min(window.innerWidth - tipRect.width - 8, rect.right - tipRect.width)));
		const top = snap(rect.top - tipRect.height - 6 >= 8 ? rect.top - tipRect.height - 6 : rect.bottom + 6);
		tip.style.left = `${left}px`;
		tip.style.top = `${top}px`;
	}

	paintStateMetrics(ts) {
		const el = this.options.metrics;
		el.textContent = ts.metricsText;
		el.removeAttribute("title");
		el.hidden = !ts.metricsText;
		this.syncMetricsTip(ts);
	}

	setStateMetrics(ts, text, title = "") {
		ts.metricsText = text;
		ts.metricsTitle = title;
		if (this.getTabState() === ts) this.paintStateMetrics(ts);
	}

	clearMetrics(ts = this.getTabState()) {
		this.setStateMetrics(ts, "", "");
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
		metaTabs.parentElement?.classList.toggle("has-tabs", enabled);
		infoTab.dataset.selected = String(!showAssistant);
		infoTab.tabIndex = showAssistant ? -1 : 0;
		assistantTab.dataset.selected = String(showAssistant);
		assistantTab.tabIndex = showAssistant ? 0 : -1;
		tabActions.hidden = !showAssistant;
		infoContent.hidden = showAssistant;
		panel.hidden = !showAssistant;
		if (!showAssistant) {
			this.metricsHovered = false;
			this.hideMetricsTip();
			this.options.onInfoVisible?.();
		}
	}

	setActiveTab(tab) {
		const prevTab = this.activeTab;
		const target = tab === "assistant" && this.config.enabled ? "assistant" : "info";
		if (prevTab === "assistant" && target !== "assistant") {
			const cur = this.getTabState();
			if (cur?.pane && cur.pane.clientHeight > 0) cur.scrollTop = cur.pane.scrollTop;
		}
		this.activeTab = target;
		this.syncVisibility();
		if (target === "assistant") {
			this.restorePaneScroll(this.getTabState());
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

	syncRunningUI() {
		const isRunning = this.running;
		this.options.quickModelButton.disabled = isRunning;
		this.syncSendState();
	}

	syncSendState() {
		const { input, sendButton } = this.options;
		const isRunning = this.running;
		const hasPending = this.getTabState().pendingAttachments.length > 0;
		sendButton.textContent = isRunning ? "停止" : "发送";
		sendButton.dataset.running = String(isRunning);
		sendButton.disabled = !isRunning && !input.value.trim() && !hasPending;
	}

	bindPanel() {
		const { panel, form, box, input, clearButton, metaTabs, infoTab, assistantTab, messages } = this.options;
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
		messages.addEventListener("wheel", event => {
			if (event.deltaY < 0) {
				const ts = this.getTabState();
				const pane = ts?.pane;
				if (pane && pane.scrollHeight > pane.clientHeight) ts.autoScroll = false;
			}
		}, { passive: true });
		messages.addEventListener("scroll", event => {
			if (this.switchingScroll) return;
			const ts = this.getTabState();
			const pane = ts.pane;
			if (!pane || event.target !== pane || pane.clientHeight <= 0) return;
			if (this._programmaticScroll) {
				const target = this._programmaticScrollTarget;
				if (!target || (target.pane === pane && Math.abs(pane.scrollTop - target.top) <= 2)) return;
				this._programmaticScroll = false;
				this._programmaticScrollTarget = null;
			}
			ts.autoScroll = pane.scrollHeight - pane.scrollTop - pane.clientHeight <= 36;
			ts.scrollTop = pane.scrollTop;
			if (ts.msgEntries?.length > AI_MSG_WINDOW_THRESHOLD) this.scheduleMessageWindow(ts);
		}, true);
		form.addEventListener("submit", event => {
			event.preventDefault();
			if (this.running) {
				this.stop();
				return;
			}
			const ts = this.getTabState();
			const text = input.value.trim();
			const atts = ts.pendingAttachments.slice();
			if (!text && !atts.length) return;
			ts.pendingAttachments = [];
			this.renderAttachments(ts);
			input.value = "";
			input.style.height = "";
			input.style.overflowY = "hidden";
			this.syncSendState();
			this.sendPrompt(text, atts);
		});
		input.addEventListener("keydown", event => {
			if (event.key === "Enter" && !event.shiftKey && !event.isComposing) {
				event.preventDefault();
				if (!this.running && (input.value.trim() || this.getTabState().pendingAttachments.length)) form.requestSubmit();
			}
		});
		input.addEventListener("paste", event => {
			const items = [...(event.clipboardData?.items || [])];
			const imageFiles = items.filter(it => it.kind === "file" && it.type.startsWith("image/")).map(it => it.getAsFile()).filter(Boolean);
			if (!imageFiles.length) return;
			event.preventDefault();
			event.stopPropagation();
			void this.addAttachments(imageFiles);
		});
		if (this.options.attachments) {
			const bar = this.options.attachments;
			bar.addEventListener("dragover", event => {
				if (!this.draggingAttRef) return;
				event.preventDefault();
				event.stopPropagation();
				if (event.dataTransfer) event.dataTransfer.dropEffect = "move";
			});
			bar.addEventListener("drop", event => {
				if (!this.draggingAttRef) return;
				event.preventDefault();
				event.stopPropagation();
			});
		}
		if (panel && box) {
			let dragDepth = 0;
			const clearDropActive = () => document.querySelector(".viewer-panel")?.classList.remove("drop-active");
			const resetDragUI = () => {
				dragDepth = 0;
				box.classList.remove("drag-over");
				clearDropActive();
			};
			const hasDragFiles = dt => Boolean(!this.draggingAttRef && dt && Array.from(dt.types || []).includes("Files"));
			panel.addEventListener("dragenter", event => {
				if (!hasDragFiles(event.dataTransfer)) return;
				event.preventDefault();
				event.stopPropagation();
				dragDepth++;
				clearDropActive();
				box.classList.add("drag-over");
			});
			panel.addEventListener("dragover", event => {
				if (!hasDragFiles(event.dataTransfer)) return;
				event.preventDefault();
				event.stopPropagation();
				event.dataTransfer.dropEffect = "copy";
				clearDropActive();
				box.classList.add("drag-over");
			});
			panel.addEventListener("dragleave", event => {
				if (!dragDepth) return;
				event.stopPropagation();
				dragDepth = Math.max(0, dragDepth - 1);
				if (!dragDepth) box.classList.remove("drag-over");
			});
			panel.addEventListener("drop", event => {
				if (!hasDragFiles(event.dataTransfer)) return;
				event.preventDefault();
				event.stopPropagation();
				resetDragUI();
				const files = [...(event.dataTransfer?.files || [])].filter(isSupportedImageFile);
				if (files.length) void this.addAttachments(files);
			});
			document.addEventListener("dragend", resetDragUI);
		}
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
		const metrics = this.options.metrics;
		if (metrics) {
			metrics.addEventListener("pointerenter", () => {
				this.metricsHovered = true;
				this.syncMetricsTip();
			});
			metrics.addEventListener("pointerleave", () => {
				this.metricsHovered = false;
				this.hideMetricsTip();
			});
			window.addEventListener("blur", () => {
				this.metricsHovered = false;
				this.hideMetricsTip();
			});
			window.addEventListener("pointerdown", () => {
				if (!metrics.matches(":hover")) {
					this.metricsHovered = false;
					this.hideMetricsTip();
				}
			});
			window.addEventListener("resize", () => this.syncMetricsTip());
		}
		this.syncRunningUI();
	}

	resetConversation() {
		const ts = this.getTabState();
		if (ts.windowRaf) {
			cancelAnimationFrame(ts.windowRaf);
			ts.windowRaf = 0;
		}
		this.clearTabAttachments(ts);
		ts.session = this.newSession();
		ts.autoScroll = true;
		ts.scrollTop = 0;
		ts.msgEntries = [];
		ts.pane.replaceChildren();
		this.renderAttachments(ts);
		this.clearMetrics(ts);
		this.syncSendState();
	}

	stop() {
		this.getTabState().abortController?.abort();
	}

	setStateRunning(ts, flag) {
		ts.running = flag;
		if (this.getTabState() === ts) this.syncRunningUI();
	}

	messageContainer(ts) {
		return ts.pane;
	}

	scrollToBottom(ts = this.getTabState(), force = false) {
		if (this.getTabState() !== ts) return;
		if (!force && !ts.autoScroll) return;
		this._scrollPendingTs = ts;
		this._scrollPendingForce = Boolean(this._scrollPendingForce || force);
		if (this._scrollRaf) return;
		this._scrollRaf = requestAnimationFrame(() => {
			this._scrollRaf = 0;
			const targetTs = this._scrollPendingTs;
			const forced = this._scrollPendingForce;
			this._scrollPendingTs = null;
			this._scrollPendingForce = false;
			if (!targetTs || this.getTabState() !== targetTs || (!forced && !targetTs.autoScroll)) return;
			const pane = targetTs.pane;
			if (!pane?.isConnected) return;
			const maxTop = Math.max(0, pane.scrollHeight - pane.clientHeight);
			if (Math.abs(pane.scrollTop - maxTop) >= 1) {
				this.setProgrammaticScroll(pane, maxTop);
			}
			targetTs.scrollTop = maxTop;
		});
	}

	appendMessage(role, ts = this.getTabState(), forceScroll = false) {
		const item = document.createElement("div");
		item.className = `ai-msg ai-msg-${role}`;
		this.messageContainer(ts).append(item);
		ts.msgEntries.push({ node: item, placeholder: null, height: 0, detached: false });
		if (ts.msgEntries.length > AI_MSG_WINDOW_THRESHOLD) this.scheduleMessageWindow(ts);
		this.scrollToBottom(ts, forceScroll);
		return item;
	}

	appendStepNote(stepsWrap, className, text, ts = this.getTabState()) {
		const chip = document.createElement("div");
		chip.className = `ai-step ${className}`;
		chip.textContent = text;
		stepsWrap.append(chip);
		this.scrollToBottom(ts);
		return chip;
	}

	async sendPrompt(userText, turnAttachments = []) {
		let ownerTab = this.options.getTab();
		if (!ownerTab || ownerTab.closed) {
			for (const att of turnAttachments) revokeAttachmentThumbURL(att);
			return;
		}
		const ownerTabId = ownerTab.id;
		if (ownerTabId !== this.currentTabId) this.switchTab(ownerTabId);
		const ts = this.getTabState(ownerTabId);
		const initialSession = ts.session;
		const restoreOrRevokeAttachments = () => {
			if (!turnAttachments.length) return;
			if (!ownerTab.closed && this.tabStates.get(ownerTabId) === ts && ts.session === initialSession) {
				ts.pendingAttachments.unshift(...turnAttachments);
				if (this.getTabState() === ts) {
					this.renderAttachments(ts);
					this.syncSendState();
				}
			} else {
				for (const att of turnAttachments) revokeAttachmentThumbURL(att);
			}
		};
		if (ts.running || this.hydratingConfig) {
			restoreOrRevokeAttachments();
			return;
		}
		const preProfile = this.activeProfile();
		if (this.options.ensureConfig && ((preProfile?.hasKey && !preProfile?.key) || this.options.needsConfigHydration?.())) {
			this.hydratingConfig = true;
			let hydrated = false;
			try {
				hydrated = Boolean(await this.options.ensureConfig());
			} catch {
				hydrated = false;
			} finally {
				this.hydratingConfig = false;
			}
			const stillOwned = !ownerTab.closed && this.tabStates.get(ownerTabId) === ts && ts.session === initialSession && !ts.running;
			if (!stillOwned) {
				restoreOrRevokeAttachments();
				return;
			}
			if (!hydrated) {
				restoreOrRevokeAttachments();
				this.appendMessage("error", ts).textContent = "读取配置失败";
				return;
			}
		}
		if (ownerTab.closed || this.tabStates.get(ownerTabId) !== ts || ts.session !== initialSession || ts.running) {
			restoreOrRevokeAttachments();
			return;
		}
		const session = ts.session;
		const profile = this.activeProfile();
		if (!profile) {
			restoreOrRevokeAttachments();
			this.appendMessage("error", ts).textContent = "请先新增配置";
			return;
		}
		let ep;
		try {
			({ ep } = validateProfile(profile, true));
		} catch (err) {
			restoreOrRevokeAttachments();
			this.appendMessage("error", ts).textContent = err.message || "配置无效";
			return;
		}
		const protocol = profile.protocol;
		if (turnAttachments.length) this.archiveAttachments(ts, turnAttachments);
		const effectiveText = userText || (turnAttachments.length ? "请结合附带图片处理当前文档。" : "");
		ts.autoScroll = true;
		const userNode = this.appendMessage("user", ts, true);
		if (turnAttachments.length) {
			const imgsWrap = document.createElement("div");
			imgsWrap.className = "ai-msg-images";
			for (const att of turnAttachments) {
				if (att.thumbIsObjectURL && att.thumbURL) ts.messageObjectURLs.add(att.thumbURL);
				const img = document.createElement("img");
				img.className = "ai-msg-image";
				img.src = att.thumbURL;
				img.alt = att.name || "";
				img.draggable = false;
				imgsWrap.append(img);
			}
			userNode.append(imgsWrap);
		}
		if (userText) userNode.append(document.createTextNode(userText));
		const turnNode = this.appendMessage("assistant", ts, true);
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
		const finishThink = () => {
			if (!thinkDetails.hidden && thinkDetails.classList.contains("running")) {
				thinkDetails.className = "ai-think done";
				thinkSummary.textContent = "思考分析 · 已完成";
			}
		};

		this.clearMetrics(ts);

		const abortController = new AbortController();
		ts.abortController = abortController;
		this.setStateRunning(ts, true);

		const visionKey = `${protocol}|${ep}|${profile.model}`;
		if (!session.contentStore) session.contentStore = createContentStore();
		const switchedProtocol = Boolean(session.protocol && session.protocol !== protocol);
		const switchedTarget = Boolean((session.profileName && session.profileName !== profile.name) || (session.endpoint && session.endpoint !== ep) || (session.model && session.model !== profile.model));
		if (switchedProtocol || switchedTarget) {
			session.budgetOverride = null;
			session.tokenScale = 1;
		}
		const switchedGeminiTarget = protocol === "gemini" && switchedTarget;
		if (session.transcript.length && (switchedProtocol || switchedGeminiTarget)) {
			session.summary = AI_PROMPTS.buildFallbackSummary(session.summary, session.transcript.slice(-12));
			session.geminiInteractionId = "";
			session.geminiEstTokens = 0;
			if (switchedProtocol) {
				session.openaiInput = [];
				session.anthropicMessages = [];
			}
		}
		session.profileName = profile.name;
		session.protocol = protocol;
		session.endpoint = ep;
		session.model = profile.model;

		let budget = this.resolveSessionBudget(profile, session);
		const preparedUser = prepareUserTurnContent(effectiveText, budget, session.contentStore);
		const turnRecord = {
			user: preparedUser.truncated ? `${effectiveText.slice(0, 800)}...[长输入已缓存为${preparedUser.contentId}]` : effectiveText,
			steps: [],
			reply: "",
			memory: { lastFlow: null, recentObjects: [], readPages: [], droppedTools: [], cachedContents: [] },
		};
		const toolRuntime = { contentStore: session.contentStore, getBudget: () => budget };

		let lastCompactStep = -99;
		let consecutiveOverflowRetries = 0;
		let pendingStepTools = [];
		let visionRetried = false;
		let payloadImageRetried = false;
		let toolArrayRetried = false;
		let geminiResetRetried = false;
		let sentImageInStep = false;
		let sentArrayToolOutput = false;
		let emptyTruncatedCount = 0;
		let lastTruncatedText = "";
		let lastErrorSig = "";
		let consecutiveErrorCount = 0;
		let fullText = "";
		let pendingThink = "";
		let thinkTextNode = null;
		let renderDirty = false;
		let renderRaf = 0;

		const flushRender = () => {
			if (renderRaf) {
				cancelAnimationFrame(renderRaf);
				renderRaf = 0;
			}
			let touched = false;
			if (pendingThink) {
				if (!thinkTextNode) {
					thinkTextNode = document.createTextNode(pendingThink);
					thinkBody.append(thinkTextNode);
				} else {
					thinkTextNode.appendData(pendingThink);
				}
				pendingThink = "";
				if (thinkDetails.open) touched = true;
			}
			if (renderDirty) {
				mdRenderer.update(fullText);
				renderDirty = false;
				touched = true;
			}
			if (touched && ts.autoScroll) this.scrollToBottom(ts);
		};
		const scheduleRender = () => {
			if (renderRaf) return;
			renderRaf = requestAnimationFrame(flushRender);
		};

		let firstTokenMs = 0;
		let genMs = 0;
		let stepReqStart = 0;
		let stepGenStart = 0;
		let stepLastDelta = 0;
		let totalInputTokens = 0;
		let completedTokens = 0;
		let stepEstTokens = 0;
		let stepThinkEstTokens = 0;
		let lastMetricPaint = 0;

		const formatMetricsTitle = (inTok, outTok, sec, ttftMs) => {
			const parts = [];
			if (inTok > 0) parts.push(`输入 ${inTok} token`);
			parts.push(`输出 ${outTok} token`);
			parts.push(`生成 ${sec.toFixed(1)} s`);
			if (ttftMs > 0) parts.push(`首字 ${(ttftMs / 1000).toFixed(1)} s`);
			return parts.join(" · ");
		};

		const paintSpeed = (force = false) => {
			const now = performance.now();
			if (!force && now - lastMetricPaint < 150) return;
			const activeMs = stepGenStart > 0 ? Math.max(0, (force ? (stepLastDelta || now) : now) - stepGenStart) : 0;
			const totalSec = (genMs + activeMs) / 1000;
			const totalTok = completedTokens + Math.round(stepEstTokens);
			if (totalTok > 0 && totalSec >= 0.08) {
				const speed = Math.max(1, Math.round(totalTok / totalSec));
				this.setStateMetrics(ts, `${speed} token/s`, formatMetricsTitle(totalInputTokens, totalTok, totalSec, firstTokenMs));
				lastMetricPaint = now;
			}
		};

		const buildSafeUserPromptText = () => {
			const limitTokens = Math.max(600, Math.min(budget.singleToolTokens || 12000, Math.floor(budget.compactTriggerTokens * 0.25)));
			const maxTokens = Math.max(400, limitTokens - 220);
			let entry = preparedUser.contentId ? session.contentStore.get(preparedUser.contentId) : null;
			if (!entry) {
				if (!effectiveText || estimateTokens(effectiveText) <= limitTokens || !session.contentStore) {
					return effectiveText;
				}
				entry = session.contentStore.put("input", "user", effectiveText);
				preparedUser.contentId = entry.id;
				preparedUser.truncated = true;
				turnRecord.user = `${effectiveText.slice(0, 800)}...[长输入已缓存为${entry.id}]`;
			}
			const end = sliceEndByTokens(entry.text, 0, maxTokens);
			const remain = Math.max(0, entry.totalChars - end);
			const clipNote = entry.clipped ? `（原始${entry.originalChars}字符，已缓存前${entry.totalChars}字符）` : "";
			return `${entry.text.slice(0, end)}\n\n[长输入已缓存为${entry.id}：共${entry.totalChars}字符${clipNote}，以上为第0-${end}字符，剩余${remain}字符，可用read_content(id="${entry.id}", offset=${end})续读或query检索。]`;
		};

		const buildResumePrompt = async () => {
			const latestCtx = await this.options.getContextPrompt(abortController.signal, ownerTab);
			turnRecord.memory.cachedContents = session.contentStore ? session.contentStore.listSummary(8) : [];
			return AI_PROMPTS.buildResumeTurn(latestCtx, buildSafeUserPromptText(), turnRecord.steps, turnRecord.memory);
		};

		const recordToolMemory = (toolName, resultObj, toolArgs = null) => {
			if (!resultObj || typeof resultObj !== "object") return;
			const mem = turnRecord.memory;
			const rawTabId = Number(toolArgs?.tabId);
			const crossTabPrefix = Number.isInteger(rawTabId) && rawTabId >= 1 && rawTabId !== ownerTab?.id ? `标签${rawTabId}` : "";
			if (toolName === "append_flow_content" && Number(resultObj.endPage) > 0) {
				mem.lastFlow = { startPage: Number(resultObj.startPage) || 1, endPage: Number(resultObj.endPage), cursorY: Number(resultObj.cursorY) || 0 };
			}
			if (toolName === "read_pages_text" && Array.isArray(resultObj.pages) && resultObj.pages.length) {
				const firstP = resultObj.pages[0].page;
				const lastP = resultObj.pages[resultObj.pages.length - 1].page;
				const label = `${crossTabPrefix}${firstP === lastP ? `第${firstP}页` : `第${firstP}-${lastP}页`}`;
				if (!mem.readPages.includes(label)) mem.readPages.push(label);
				if (mem.readPages.length > 20) mem.readPages.shift();
			}
			const ids = [];
			if (resultObj.objectID) ids.push(String(resultObj.objectID));
			else if (Array.isArray(resultObj.ids)) ids.push(...resultObj.ids.slice(0, 3).map(String));
			else if (Array.isArray(resultObj.objectIDs)) ids.push(...resultObj.objectIDs.slice(0, 3).map(String));
			if (ids.length && !crossTabPrefix) {
				const memPage = Number(resultObj.page) || Number(resultObj.targetPage) || Number(resultObj.endPage) || 0;
				const pagePrefix = memPage > 0 ? `第${memPage}页 ` : "";
				const entry = `${pagePrefix}id=${ids.join(",")}`;
				mem.recentObjects = [...mem.recentObjects.filter(v => v !== entry), entry].slice(-12);
			}
		};

		const pushUserMessage = content => {
			if (protocol === "openai") session.openaiInput.push({ role: "user", content });
			else if (protocol === "anthropic") session.anthropicMessages.push({ role: "user", content });
		};

		const pushToolOutputs = toolOutputs => {
			if (protocol === "openai") {
				const useArrayOutput = !unsupportedMultimodalToolOutput.has(visionKey);
				let usedArray = false;
				const fallbackImages = [];
				for (const { tc, text, imageBase64, imageMime } of toolOutputs) {
					const mime = imageMime || "image/png";
					if (imageBase64 && useArrayOutput) {
						usedArray = true;
						session.openaiInput.push({
							type: "function_call_output",
							call_id: tc.id,
							output: [
								{ type: "input_text", text },
								{ type: "input_image", image_url: `data:${mime};base64,${imageBase64}` },
							],
						});
					} else {
						session.openaiInput.push({ type: "function_call_output", call_id: tc.id, output: text });
						if (imageBase64) fallbackImages.push({ type: "input_image", image_url: `data:${mime};base64,${imageBase64}` });
					}
				}
				if (fallbackImages.length) {
					session.openaiInput.push({
						role: "user",
						content: [{ type: "input_text", text: AI_PROMPTS.imagePreviewLabel }, ...fallbackImages],
					});
				}
				return usedArray;
			}
			if (protocol === "anthropic") {
				const userContent = toolOutputs.map(({ tc, text, imageBase64, imageMime, isError }) => {
					const blocks = [{ type: "text", text }];
					if (imageBase64) blocks.push({ type: "image", source: { type: "base64", media_type: imageMime || "image/png", data: imageBase64 } });
					const entry = { type: "tool_result", tool_use_id: tc.id, content: blocks };
					if (isError) entry.is_error = true;
					return entry;
				});
				session.anthropicMessages.push({ role: "user", content: userContent });
			}
			return false;
		};

		let gotAssistantTurn = false;
		let userMsgPushedLen = -1;
		let pendingGeminiToolResult = false;
		const resetGeminiInteraction = () => {
			if (protocol !== "gemini" || !session.geminiInteractionId) return;
			session.summary = AI_PROMPTS.buildFallbackSummary(session.summary, [...session.transcript, turnRecord].slice(-12));
			session.geminiInteractionId = "";
			session.geminiEstTokens = 0;
			pendingGeminiToolResult = false;
		};

		try {
			const contextHeader = await this.options.getContextPrompt(abortController.signal, ownerTab);
			const attNote = AI_PROMPTS.buildAttachmentNote(turnAttachments);
			const promptBody = attNote ? `${attNote}\n${preparedUser.text}` : preparedUser.text;
			const promptWithContext = AI_PROMPTS.buildUserTurn(contextHeader, promptBody);
			if (protocol === "openai") sanitizeOpenAIInput(session.openaiInput);
			else if (protocol === "anthropic") sanitizeAnthropicMessages(session.anthropicMessages);
			pruneSession(session, budget);
			const initVisionEnabled = !unsupportedVision.has(visionKey);
			const initTools = getActiveToolSchemas(initVisionEnabled);
			const initSys = AI_PROMPTS.buildSystemPrompt(initVisionEnabled, session.summary);
			const attachVision = turnAttachments.length > 0 && initVisionEnabled;
			const initPendingInput = attachVision
				? [{ type: "text", text: promptWithContext }, ...turnAttachments.map(() => ({ type: "image" }))]
				: promptWithContext;
			if (session.transcript.length >= 2 && estimateSessionTokens(session, protocol, initSys, initTools, initPendingInput) > budget.compactTriggerTokens) {
				await compactSession(session, protocol, profile, abortController.signal, KEEP_RECENT_TURNS);
				lastCompactStep = 0;
				this.appendStepNote(stepsWrap, "done", "压缩对话 · 已精简", ts);
			}
			userMsgPushedLen = protocol === "openai" ? session.openaiInput.length : protocol === "anthropic" ? session.anthropicMessages.length : -1;
			let geminiInput = promptWithContext;
			if (attachVision) {
				const visionEncoded = await Promise.all(turnAttachments.map(a => resolveAttachmentVisionBase64(a)));
				sentImageInStep = true;
				if (protocol === "openai") {
					pushUserMessage([
						{ type: "input_text", text: promptWithContext },
						...turnAttachments.map((a, idx) => ({ type: "input_image", image_url: `data:${a.visionMime};base64,${visionEncoded[idx]}` })),
					]);
				} else if (protocol === "anthropic") {
					pushUserMessage([
						{ type: "text", text: promptWithContext },
						...turnAttachments.map((a, idx) => ({ type: "image", source: { type: "base64", media_type: a.visionMime, data: visionEncoded[idx] } })),
					]);
				} else {
					geminiInput = [
						{ type: "text", text: promptWithContext },
						...turnAttachments.map((a, idx) => ({ type: "image", data: visionEncoded[idx], mime_type: a.visionMime })),
					];
				}
			} else {
				pushUserMessage(promptWithContext);
			}
			for (const att of turnAttachments) {
				att.visionBase64 = "";
				att.visionBlob = null;
			}

			for (let step = 0; ; step++) {
				if (abortController.signal.aborted || ownerTab?.closed) break;
				if (protocol === "openai") sanitizeOpenAIInput(session.openaiInput);
				else if (protocol === "anthropic") sanitizeAnthropicMessages(session.anthropicMessages);
				pruneSession(session, budget);
				let visionEnabled = !unsupportedVision.has(visionKey);
				let tools = getActiveToolSchemas(visionEnabled);
				let systemPrompt = AI_PROMPTS.buildSystemPrompt(visionEnabled, session.summary);
				const stepPendingInput = protocol === "gemini" ? geminiInput : null;
				if (step > 0 && step - lastCompactStep >= 2 && estimateSessionTokens(session, protocol, systemPrompt, tools, stepPendingInput) > budget.compactTriggerTokens) {
					pruneSession(session, budget, { keepRecentTurns: 0, keepInTurnTools: Math.max(1, pendingStepTools.length) });
					if (estimateSessionTokens(session, protocol, systemPrompt, tools, stepPendingInput) > budget.compactTriggerTokens) {
						if (pendingStepTools.length) turnRecord.memory.droppedTools = [...pendingStepTools];
						await compactSession(session, protocol, profile, abortController.signal, 0, turnRecord);
						lastCompactStep = step;
						this.appendStepNote(stepsWrap, "done", "压缩对话 · 已精简", ts);
						const resumeText = await buildResumePrompt();
						if (protocol === "gemini") geminiInput = resumeText;
						else pushUserMessage(resumeText);
						pendingStepTools = [];
						systemPrompt = AI_PROMPTS.buildSystemPrompt(visionEnabled, session.summary);
					}
				}
				const estRawReqTokens = estimateSessionTokens(session, protocol, systemPrompt, tools, protocol === "gemini" ? geminiInput : null, false);
				const stepFullTextBase = fullText;
				const stepThinkBaseLen = (thinkTextNode ? thinkTextNode.data.length : 0) + pendingThink.length;
				const stepThinkWasHidden = thinkDetails.hidden;
				const stepThinkPrevClass = thinkDetails.className;
				const stepThinkPrevSummary = thinkSummary.textContent;
				const stepFirstTokenMsBase = firstTokenMs;
				let turnText = "";
				let receivedAnyDelta = false;
				const rollbackStepStream = () => {
					if (renderRaf) {
						cancelAnimationFrame(renderRaf);
						renderRaf = 0;
					}
					turnText = "";
					receivedAnyDelta = false;
					stepGenStart = 0;
					stepLastDelta = 0;
					stepEstTokens = 0;
					stepThinkEstTokens = 0;
					firstTokenMs = stepFirstTokenMsBase;
					if (fullText !== stepFullTextBase || renderDirty) {
						fullText = stepFullTextBase;
						renderDirty = false;
						mdRenderer.update(fullText);
					}
					pendingThink = "";
					if (thinkTextNode && thinkTextNode.data.length > stepThinkBaseLen) {
						thinkTextNode.data = thinkTextNode.data.slice(0, stepThinkBaseLen);
					}
					if (stepThinkBaseLen === 0 && thinkTextNode) {
						thinkTextNode.remove();
						thinkTextNode = null;
					}
					thinkDetails.hidden = stepThinkWasHidden;
					thinkDetails.className = stepThinkPrevClass;
					thinkSummary.textContent = stepThinkPrevSummary;
				};
				stepReqStart = performance.now();
				stepGenStart = 0;
				stepLastDelta = 0;
				stepEstTokens = 0;
				stepThinkEstTokens = 0;
				const onDelta = delta => {
					if (!delta?.text) return;
					receivedAnyDelta = true;
					const now = performance.now();
					if (!stepGenStart) {
						stepGenStart = now;
						if (!firstTokenMs) firstTokenMs = Math.max(1, now - stepReqStart);
					}
					stepLastDelta = now;
					const deltaTok = estimateTokens(delta.text);
					stepEstTokens += deltaTok;
					if (delta.type === "thinking") {
						stepThinkEstTokens += deltaTok;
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
					for (let attempt = 0; ; attempt++) {
						try {
							stepReqStart = performance.now();
							if (protocol === "gemini") {
								result = await streamTurnGemini(profile, systemPrompt, tools, session, geminiInput, onDelta, abortController.signal);
							} else if (protocol === "anthropic") {
								result = await streamTurnAnthropic(profile, systemPrompt, tools, session, budget, onDelta, abortController.signal);
							} else {
								result = await streamTurnOpenAI(profile, systemPrompt, tools, session, onDelta, abortController.signal);
							}
							break;
						} catch (streamErr) {
							if ((!receivedAnyDelta || streamErr?.incompleteStream) && attempt < STREAM_RETRY_DELAYS.length && isRetryableStreamError(streamErr)) {
								rollbackStepStream();
								const delayMs = Number(streamErr?.retryAfterMs) > 0 ? Math.min(30000, Math.round(Number(streamErr.retryAfterMs))) : STREAM_RETRY_DELAYS[attempt];
								const retryChip = this.appendStepNote(stepsWrap, "running", `重试请求 · 第${attempt + 1}次`, ts);
								try {
									await abortableDelay(delayMs, abortController.signal);
									retryChip.className = "ai-step done";
								} catch (delayErr) {
									if (delayErr?.name === "AbortError") {
										retryChip.className = "ai-step skipped";
										retryChip.textContent = "重试请求 · 已中止";
									} else {
										retryChip.className = "ai-step failed";
									}
									throw delayErr;
								}
								continue;
							}
							throw streamErr;
						}
					}
				} catch (err) {
					if (protocol === "openai" && sentArrayToolOutput && !toolArrayRetried && isToolOutputArrayUnsupportedError(err)) {
						toolArrayRetried = true;
						sentArrayToolOutput = false;
						unsupportedMultimodalToolOutput.add(visionKey);
						if (downgradeOpenAIToolOutputImages(session)) {
							rollbackStepStream();
							step--;
							continue;
						}
					}
					if (sentImageInStep && !payloadImageRetried && isPayloadTooLargeError(err)) {
						rollbackStepStream();
						payloadImageRetried = true;
						sentImageInStep = false;
						sentArrayToolOutput = false;
						geminiInput = stripSessionImages(session, geminiInput, AI_PROMPTS.payloadStrippedImage);
						this.appendStepNote(stepsWrap, "done", "优化载荷 · 省略大图", ts);
						step--;
						continue;
					}
					if (sentImageInStep && !visionRetried && isVisionUnsupportedError(err)) {
						rollbackStepStream();
						visionRetried = true;
						sentImageInStep = false;
						sentArrayToolOutput = false;
						unsupportedVision.add(visionKey);
						geminiInput = stripSessionImages(session, geminiInput);
						step--;
						continue;
					}
					if (consecutiveOverflowRetries < MAX_CONSECUTIVE_OVERFLOW_RETRIES && (isContextOverflowError(err) || isPayloadTooLargeError(err))) {
						rollbackStepStream();
						lastCompactStep = step;
						consecutiveOverflowRetries++;
						const reported = parseOverflowContextLimit(err);
						const useReported = reported > 0 && reported < budget.effectiveInput;
						const nextCtx = useReported ? reported : Math.max(8192, Math.floor(budget.effectiveInput * 0.5));
						const nextOutput = Math.min(budget.outputLimit || DEFAULT_OUTPUT_TOKENS, Math.max(2048, Math.floor(nextCtx * 0.25)));
						session.budgetOverride = useReported
							? { inputLimit: 0, totalContext: nextCtx, outputLimit: nextOutput }
							: { inputLimit: nextCtx, totalContext: 0, outputLimit: nextOutput };
						budget = this.resolveSessionBudget(profile, session);
						if (pendingStepTools.length) turnRecord.memory.droppedTools = [...pendingStepTools];
						await compactSession(session, protocol, profile, abortController.signal, 0, turnRecord);
						this.appendStepNote(stepsWrap, "done", "压缩对话 · 已精简", ts);
						const resumeText = await buildResumePrompt();
						if (!gotAssistantTurn) userMsgPushedLen = 0;
						pushUserMessage(resumeText);
						geminiInput = resumeText;
						pendingStepTools = [];
						step--;
						continue;
					}
					if (protocol === "gemini" && session.geminiInteractionId && !geminiResetRetried && isGeminiInteractionResetError(err)) {
						rollbackStepStream();
						geminiResetRetried = true;
						resetGeminiInteraction();
						geminiInput = await buildResumePrompt();
						step--;
						continue;
					}
					throw err;
				}
				gotAssistantTurn = true;
				pendingGeminiToolResult = protocol === "gemini" && result.toolCalls.length > 0;
				consecutiveOverflowRetries = 0;
				geminiResetRetried = false;
				payloadImageRetried = false;
				pendingStepTools = [];
				turnRecord.memory.droppedTools = [];
				if (result.serverInputTokens > 0 && estRawReqTokens > 500) {
					session.tokenScale = Math.max(0.6, Math.min(2.2, result.serverInputTokens / estRawReqTokens));
				}
				flushRender();
				if (mdRenderer.finish() && ts.autoScroll) this.scrollToBottom(ts);
				if (result.inputTokens > 0) totalInputTokens += result.inputTokens;
				const stepOut = result.outputTokens > 0
					? result.outputTokens
					: (stepEstTokens > 0
						? Math.max(1, Math.round(stepEstTokens))
						: (result.toolCalls.length ? Math.max(1, Math.round(estimatePayloadTokens(result.toolCalls))) : 0));
				if (stepOut > 0) {
					const reqElapsedMs = Math.max(50, result.reqEnd - result.reqStart);
					const streamSpanMs = result.firstDeltaAt > 0 && result.lastDeltaAt >= result.firstDeltaAt ? result.lastDeltaAt - result.firstDeltaAt : 0;
					const waitBeforeFirstMs = result.firstDeltaAt > 0 ? Math.max(0, result.firstDeltaAt - result.reqStart) : reqElapsedMs;
					const visibleThinkTok = stepThinkEstTokens || estimateTokens(result.thinking);
					const hiddenThought = (result.thoughtTokens > 0 && visibleThinkTok < result.thoughtTokens * 0.5)
						|| (result.outputTokens > 0 && stepEstTokens > 0 && result.outputTokens > stepEstTokens * 1.8 && streamSpanMs < waitBeforeFirstMs);
					const stepDurMs = result.firstDeltaAt > 0
						? ((hiddenThought || streamSpanMs < 250) ? Math.max(50, result.lastDeltaAt - result.reqStart) : streamSpanMs)
						: reqElapsedMs;
					genMs += stepDurMs;
					completedTokens += stepOut;
				}
				stepGenStart = 0;
				stepLastDelta = 0;
				stepEstTokens = 0;
				stepThinkEstTokens = 0;
				finishThink();
				paintSpeed(true);
				sentImageInStep = false;
				sentArrayToolOutput = false;
				if (!result.toolCalls.length) {
					if (result.truncated) {
						const curTrimmed = turnText.trim();
						emptyTruncatedCount = curTrimmed ? 0 : emptyTruncatedCount + 1;
						const repeated = Boolean(curTrimmed && lastTruncatedText && (curTrimmed === lastTruncatedText || (curTrimmed.length >= 64 && lastTruncatedText.includes(curTrimmed))));
						if (emptyTruncatedCount < 2 && !repeated && !abortController.signal.aborted) {
							if (curTrimmed) lastTruncatedText = curTrimmed;
							this.appendStepNote(stepsWrap, "done", "自动续写 · 接续输出", ts);
							pushUserMessage(AI_PROMPTS.continueTruncated);
							if (protocol === "gemini") geminiInput = AI_PROMPTS.continueTruncated;
							continue;
						}
					}
					if (!fullText.trim()) {
						fullText = "已完成";
						mdRenderer.update(fullText);
					}
					break;
				}
				emptyTruncatedCount = 0;
				lastTruncatedText = "";
				if (turnText && !fullText.endsWith("\n")) {
					fullText += "\n";
					mdRenderer.update(fullText);
				}
				let tabClosed = false;
				const rawToolOutputs = [];
				const batchRefreshTools = result.toolCalls.length > 1;
				const visualReadTools = new Set(["inspect_page_image", "navigate_page", "export_document", "merge_documents", "split_document", "stitch_pages", "extract_images"]);
				const concurrentReadTools = new Set(["read_content", "read_pages_text", "search_text", "inspect_page_image", "get_document_info", "list_page_objects", "get_object_detail", "get_outlines", "get_invoices", "inspect_office_source"]);
				const isConcurrentReadTool = tc => concurrentReadTools.has(tc.name)
					|| (tc.name === "manage_table" && tc.args?.action === "read")
					|| (tc.name === "edit_paragraph" && tc.args?.action === "list")
					|| (tc.name === "manage_annotations" && tc.args?.action === "list")
					|| (tc.name === "manage_header_footer" && tc.args?.action === "list");
				const maxReadConcurrency = nativeHost ? Math.max(2, nativeHost.parallelism || 2) : 2;
				if (batchRefreshTools && ownerTab) this.options.beginToolBatch?.(ownerTab);
				try {
					const calls = result.toolCalls;
					let callIdx = 0;
					while (callIdx < calls.length) {
						const firstTc = calls[callIdx];
						if (!abortController.signal.aborted && !ownerTab?.closed && !firstTc.parseError && isConcurrentReadTool(firstTc)) {
							let endIdx = callIdx + 1;
							while (endIdx < calls.length && !calls[endIdx].parseError && isConcurrentReadTool(calls[endIdx])) endIdx++;
							if (endIdx - callIdx > 1) {
								const runCalls = calls.slice(callIdx, endIdx);
								callIdx = endIdx;
								if (batchRefreshTools && ownerTab && runCalls.some(item => visualReadTools.has(item.name))) {
									await this.options.flushToolBatch?.(ownerTab);
								}
								const runChips = runCalls.map(item => this.appendStepNote(stepsWrap, "running", `${formatToolLabel(item.name, item.args)} · 进行中`, ts));
								const runResults = new Array(runCalls.length);
								let cursor = 0;
								const workers = Math.min(maxReadConcurrency, runCalls.length);
								await Promise.all(Array.from({ length: workers }, async () => {
									while (true) {
										const i = cursor++;
										if (i >= runCalls.length) break;
										const tc = runCalls[i];
										const label = formatToolLabel(tc.name, tc.args);
										const chip = runChips[i];
										if (abortController.signal.aborted) {
											chip.className = "ai-step skipped";
											chip.textContent = `${label} · 已中止`;
											runResults[i] = { tc, outputObj: { error: "用户已中止" }, imageBase64: "", imageMime: "image/png", isError: true, passthrough: false, textLabel: "" };
											continue;
										}
										if (ownerTab?.closed) {
											tabClosed = true;
											chip.className = "ai-step failed";
											chip.textContent = `${label} · 标签关闭`;
											runResults[i] = { tc, outputObj: { error: "文档标签已关闭" }, imageBase64: "", imageMime: "image/png", isError: true, passthrough: false, textLabel: "" };
											continue;
										}
										try {
											const execRes = await this.options.executeTool(tc.name, tc.args || {}, ownerTab, abortController.signal, null, toolRuntime);
											let imageBase64 = "";
											let imageMime = "image/png";
											if (execRes?.imageBase64 && !unsupportedVision.has(visionKey)) {
												imageBase64 = execRes.imageBase64;
												imageMime = execRes.imageMime || "image/png";
												sentImageInStep = true;
											}
											const outputObj = execRes?.result ?? { ok: true };
											const textLabel = execRes?.detail ? `${label} · ${execRes.detail}` : label;
											chip.className = "ai-step done";
											chip.textContent = textLabel;
											runResults[i] = { tc, outputObj, imageBase64, imageMime, isError: false, passthrough: Boolean(execRes?.passthrough), textLabel };
										} catch (err) {
											if (err?.code === "TAB_CLOSED") tabClosed = true;
											let outputObj;
											if (err?.name === "AbortError" || abortController.signal.aborted) {
												chip.className = "ai-step skipped";
												chip.textContent = `${label} · 已中止`;
												outputObj = { error: "用户已中止" };
											} else {
												chip.className = "ai-step failed";
												chip.textContent = `${label} · ${formatToolErrorLabel(err)}`;
												outputObj = { error: String(err.message || err) };
											}
											runResults[i] = { tc, outputObj, imageBase64: "", imageMime: "image/png", isError: true, passthrough: false, textLabel: "" };
										}
									}
								}));
								for (let i = 0; i < runResults.length; i++) {
									const entry = runResults[i];
									if (!entry.isError) {
										recordToolMemory(entry.tc.name, entry.outputObj, entry.tc.args);
										turnRecord.steps.push(entry.textLabel);
									}
									rawToolOutputs.push({ tc: entry.tc, outputObj: entry.outputObj, imageBase64: entry.imageBase64, imageMime: entry.imageMime, isError: entry.isError, passthrough: entry.passthrough });
								}
								this.scrollToBottom(ts);
								continue;
							}
						}
						const tc = firstTc;
						callIdx++;
						if (abortController.signal.aborted) {
							rawToolOutputs.push({ tc, outputObj: { error: "用户已中止" }, imageBase64: "", isError: true, passthrough: false });
							continue;
						}
						if (ownerTab?.closed) {
							tabClosed = true;
							rawToolOutputs.push({ tc, outputObj: { error: "文档标签已关闭" }, imageBase64: "", isError: true, passthrough: false });
							continue;
						}
						if (batchRefreshTools && visualReadTools.has(tc.name) && ownerTab) {
							await this.options.flushToolBatch?.(ownerTab);
						}
						const label = formatToolLabel(tc.name, tc.args);
						if (tc.parseError) {
							this.appendStepNote(stepsWrap, "failed", `${label} · 参数截断`, ts);
							rawToolOutputs.push({ tc, outputObj: { error: AI_PROMPTS.truncatedToolArgsError }, imageBase64: "", isError: true, passthrough: false });
							continue;
						}
						const chip = this.appendStepNote(stepsWrap, "running", `${label} · 进行中`, ts);
						let outputObj;
						let imageBase64 = "";
						let imageMime = "image/png";
						let isError = false;
						let passthrough = false;
						try {
							const execRes = await this.options.executeTool(tc.name, tc.args || {}, ownerTab, abortController.signal, nextTab => {
								if (nextTab && nextTab !== ownerTab) {
									const prevTab = ownerTab;
									const prevId = prevTab?.id;
									ownerTab = nextTab;
									if (batchRefreshTools) {
										if (prevTab) void Promise.resolve(this.options.flushToolBatch?.(prevTab, true)).catch(() => {});
										this.options.beginToolBatch?.(nextTab);
									}
									if (prevId !== undefined && nextTab.id !== prevId) this.migrateTab(prevId, nextTab.id);
								}
							}, toolRuntime);
							if (execRes?.imageBase64 && !unsupportedVision.has(visionKey)) {
								imageBase64 = execRes.imageBase64;
								imageMime = execRes.imageMime || "image/png";
								sentImageInStep = true;
							}
							outputObj = execRes?.result ?? { ok: true };
							passthrough = Boolean(execRes?.passthrough);
							recordToolMemory(tc.name, outputObj, tc.args);
							const textLabel = execRes?.detail ? `${label} · ${execRes.detail}` : label;
							chip.className = "ai-step done";
							chip.textContent = textLabel;
							turnRecord.steps.push(textLabel);
						} catch (err) {
							isError = true;
							if (err?.code === "TAB_CLOSED") tabClosed = true;
							if (err?.name === "AbortError" || abortController.signal.aborted) {
								chip.className = "ai-step skipped";
								chip.textContent = `${label} · 已中止`;
								outputObj = { error: "用户已中止" };
							} else {
								chip.className = "ai-step failed";
								chip.textContent = `${label} · ${formatToolErrorLabel(err)}`;
								outputObj = { error: String(err.message || err) };
							}
						}
						this.scrollToBottom(ts);
						rawToolOutputs.push({ tc, outputObj, imageBase64, imageMime, isError, passthrough });
					}
				} finally {
					if (batchRefreshTools && ownerTab) await this.options.flushToolBatch?.(ownerTab, true);
				}
				const toolOutputs = packStepToolOutputs(rawToolOutputs, budget, session.contentStore);
				const allFailed = toolOutputs.length > 0 && toolOutputs.every(o => o.isError);
				if (allFailed && !abortController.signal.aborted && !tabClosed) {
					const errSig = toolOutputs.map(o => `${o.tc.name}|${JSON.stringify(o.tc.args || {})}|${o.text}`).join(";;");
					if (errSig === lastErrorSig) consecutiveErrorCount++;
					else {
						lastErrorSig = errSig;
						consecutiveErrorCount = 1;
					}
				} else {
					lastErrorSig = "";
					consecutiveErrorCount = 0;
				}
				pendingStepTools = toolOutputs.map(o => o.tc.name);
				if (protocol === "gemini") {
					geminiInput = toolOutputs.map(({ tc, text, imageBase64, imageMime }) => {
						const parts = [{ type: "text", text }];
						if (imageBase64) parts.push({ type: "image", data: imageBase64, mime_type: imageMime || "image/png" });
						return { type: "function_result", name: tc.name, call_id: tc.id, result: parts };
					});
				} else {
					sentArrayToolOutput = pushToolOutputs(toolOutputs);
				}
				let haltNote = "";
				if (abortController.signal.aborted) haltNote = "任务中止 · 用户停止";
				else if (tabClosed) haltNote = "任务中止 · 标签关闭";
				else if (consecutiveErrorCount >= MAX_CONSECUTIVE_TOOL_ERRORS) haltNote = "任务中止 · 连续失败";
				if (haltNote) {
					this.appendStepNote(stepsWrap, "skipped", haltNote, ts);
					if (protocol === "anthropic") {
						session.anthropicMessages.push({ role: "assistant", content: [{ type: "text", text: `${haltNote}。` }] });
					}
					if (protocol === "gemini") resetGeminiInteraction();
					break;
				}
			}
			if (protocol === "gemini" && pendingGeminiToolResult) resetGeminiInteraction();
			turnRecord.reply = fullText.trim();
			session.transcript.push(turnRecord);
		} catch (err) {
			if (protocol === "gemini" && pendingGeminiToolResult) resetGeminiInteraction();
			if (!gotAssistantTurn && userMsgPushedLen >= 0) {
				if (protocol === "openai" && session.openaiInput.length > userMsgPushedLen) session.openaiInput.length = userMsgPushedLen;
				if (protocol === "anthropic" && session.anthropicMessages.length > userMsgPushedLen) session.anthropicMessages.length = userMsgPushedLen;
			} else if (protocol === "anthropic" && session.anthropicMessages.at(-1)?.role === "user") {
				session.anthropicMessages.push({ role: "assistant", content: [{ type: "text", text: "本次操作未完成。" }] });
			}
			if (protocol === "openai") sanitizeOpenAIInput(session.openaiInput);
			else if (protocol === "anthropic") sanitizeAnthropicMessages(session.anthropicMessages);
			if (stepGenStart > 0 && stepEstTokens > 0) {
				genMs += Math.max(50, (stepLastDelta || performance.now()) - stepGenStart);
				completedTokens += Math.round(stepEstTokens);
			}
			if (err?.name === "AbortError") {
				this.appendStepNote(stepsWrap, "skipped", "任务中止 · 用户停止", ts);
			} else {
				this.appendStepNote(stepsWrap, "failed", `请求失败 · ${formatRequestErrorLabel(err)}`, ts);
			}
		} finally {
			flushRender();
			mdRenderer.finish();
			if (ts.abortController === abortController) ts.abortController = null;
			this.setStateRunning(ts, false);
			finishThink();
			if (ts.session === session) {
				if (completedTokens > 0 && genMs > 0) {
					const sec = genMs / 1000;
					const speed = Math.max(1, Math.round(completedTokens / sec));
					this.setStateMetrics(
						ts,
						`${speed} token/s`,
						formatMetricsTitle(totalInputTokens, completedTokens, sec, firstTokenMs)
					);
				} else {
					this.clearMetrics(ts);
				}
			}
			this.scrollToBottom(ts);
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
		attachments: document.querySelector("#assistantAttachments"),
		input: document.querySelector("#assistantInput"),
		quickModelButton: document.querySelector("#assistantQuickModel"),
		quickModelLabel: document.querySelector("#assistantQuickModelLabel"),
		quickModelMenu: document.querySelector("#assistantQuickModelMenu"),
		sendButton: document.querySelector("#assistantSendButton"),
	};
	let settings = window.ofdgoConfig.defaultIntelligence();
	let busy = false;
	let saveQueue = Promise.resolve();
	const hasRedactedKeys = (cfg = settings) => Boolean(cfg?.profiles?.some(p => p.hasKey && !p.key));
	const ensureHydratedConfig = async (force = false) => {
		const missingKey = hasRedactedKeys();
		const need = force || api.isIntelligenceHydrated?.() === false || missingKey;
		if (!need) return true;
		let ok = false;
		try {
			ok = Boolean(await api.ensureIntelligenceConfig?.(force || missingKey));
		} catch {
			ok = false;
		}
		if (!ok || api.isIntelligenceHydrated?.() === false || hasRedactedKeys()) {
			api.reportError(new Error("读取配置失败"));
			return false;
		}
		return true;
	};
	const persistModelCache = (profiles = settings.profiles) => {
		const validNames = profiles.map(p => p.name);
		saveCachedModels(controller.cachedModels, validNames);
		saveCachedModelLimits(controller.modelLimits, validNames);
	};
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
				const targetName = prof.name;
				const needsHydrate = api.isIntelligenceHydrated?.() === false || hasRedactedKeys();
				if (needsHydrate) {
					if (!await ensureHydratedConfig()) return;
					const next = window.ofdgoConfig.normalizeIntelligence(settings);
					if (next.profiles.some(p => p.name === targetName)) next.current = targetName;
					resetKeyMask();
					await applySettings(next, true);
					api.setStatus("", false);
					return;
				}
				const { next, applyCache } = readFromControls();
				next.current = targetName;
				resetKeyMask();
				await applySettings(next, true, applyCache);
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
				await commitControls("model");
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
			const ready = Boolean(ep) && (prof.protocol !== "gemini" || Boolean(prof.key) || Boolean(prof.hasKey));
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
						if (!await ensureHydratedConfig()) return;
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
		const hasKey = Boolean(ui.key.value.trim() || ((api.isIntelligenceHydrated?.() === false || hasRedactedKeys()) && active?.hasKey));
		const hasModel = Boolean(ui.model.value.trim());
		const authReady = proto !== "gemini" || hasKey;
		ui.providerName.disabled = busy || !hasActive;
		ui.providerName.parentElement?.classList.toggle("is-disabled", ui.providerName.disabled);
		ui.providerToggle.disabled = busy || !hasActive;
		ui.protocol.disabled = busy || !hasActive;
		ui.endpoint.disabled = busy || !hasActive;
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
		ui.providerName.parentElement?.classList.toggle("is-disabled", ui.providerName.disabled);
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
		ui.model.parentElement?.classList.toggle("is-disabled", ui.model.disabled);
		ui.modelToggle.hidden = !hasActive || (controller.cachedModels.get(active.name) || []).length === 0;
		syncActionButtons();
	};
	const readFromControls = () => {
		const next = window.ofdgoConfig.normalizeIntelligence(settings);
		next.enabled = ui.section.querySelector('input[name="assistantEnabled"]:checked')?.value === "true";
		const prev = getActiveProfile(next);
		if (!prev) return { next, hostChanged: false, nameError: "", applyCache: null };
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
		const applyCache = (renamed || endpointChanged || protocolChanged)
			? saved => {
				if (renamed) {
					const cached = controller.cachedModels.get(prev.name);
					controller.cachedModels.delete(prev.name);
					if (cached) controller.cachedModels.set(name, cached);
					const cachedLimits = controller.modelLimits.get(prev.name);
					controller.modelLimits.delete(prev.name);
					if (cachedLimits) controller.modelLimits.set(name, cachedLimits);
					controller.renameProfile(prev.name, name);
				}
				if (endpointChanged || protocolChanged) {
					controller.cachedModels.delete(name);
					controller.modelLimits.delete(name);
				}
				persistModelCache(saved.profiles);
			}
			: null;
		return { next, hostChanged, nameError, applyCache };
	};
	const applySettings = (raw, persist = true, onSaved = null) => {
		const target = window.ofdgoConfig.normalizeIntelligence(raw);
		if (!persist) {
			settings = target;
			syncControls();
			controller.setConfig(settings);
			return Promise.resolve(true);
		}
		const task = saveQueue.catch(() => {}).then(async () => {
			if (api.isIntelligenceHydrated?.() === false || hasRedactedKeys(settings) || hasRedactedKeys(target)) {
				syncControls();
				controller.setConfig(settings);
				api.reportError(new Error("配置尚未加载"));
				return false;
			}
			const prev = settings;
			settings = target;
			syncControls();
			controller.setConfig(settings);
			try {
				settings = await saveIntelligenceConfig(settings);
				onSaved?.(settings);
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
	const captureControlIntent = (changedField = null) => {
		const active = getActiveProfile(settings);
		const intent = { profileName: active?.name || "" };
		const checkedEnabled = ui.section.querySelector('input[name="assistantEnabled"]:checked')?.value === "true";
		if (changedField === "enabled" || (!changedField && checkedEnabled !== Boolean(settings.enabled))) {
			intent.enabled = checkedEnabled;
		}
		if (active) {
			if (changedField === "providerName" || (!changedField && ui.providerName.value !== active.name)) intent.providerName = ui.providerName.value;
			if (changedField === "protocol" || (!changedField && ui.protocol.value !== active.protocol)) intent.protocol = ui.protocol.value;
			if (changedField === "endpoint" || (!changedField && ui.endpoint.value !== active.endpoint)) intent.endpoint = ui.endpoint.value;
			if (changedField === "key" || (!changedField && ui.key.value.trim() && ui.key.value !== active.key)) intent.key = ui.key.value;
			if (changedField === "model" || (!changedField && ui.model.value !== active.model)) intent.model = ui.model.value;
		}
		return intent;
	};
	const restoreControlIntent = intent => {
		if (!intent) return;
		if (typeof intent.enabled === "boolean") {
			const radio = ui.section.querySelector(`input[name="assistantEnabled"][value="${intent.enabled ? "true" : "false"}"]`);
			if (radio) radio.checked = true;
		}
		const active = getActiveProfile(settings);
		if (!active || (intent.profileName && active.name !== intent.profileName)) return;
		if (intent.providerName !== undefined) ui.providerName.value = intent.providerName;
		if (intent.protocol !== undefined) ui.protocol.value = intent.protocol;
		if (intent.endpoint !== undefined) ui.endpoint.value = intent.endpoint;
		if (intent.key !== undefined) ui.key.value = intent.key;
		if (intent.model !== undefined) ui.model.value = intent.model;
		syncActionButtons();
	};
	const commitControls = async (changedField = null) => {
		if (api.isIntelligenceHydrated?.() === false || hasRedactedKeys()) {
			const intent = captureControlIntent(changedField);
			if (!await ensureHydratedConfig()) return { saved: false, hostChanged: false, nameError: "" };
			restoreControlIntent(intent);
		}
		const { next, hostChanged, nameError, applyCache } = readFromControls();
		let saved = true;
		if (!sameIntelligenceConfig(settings, next)) saved = await applySettings(next, true, applyCache);
		if (nameError) api.setStatus(nameError, false);
		else if (hostChanged) api.setStatus("地址已变，密钥已清", false);
		return { saved, hostChanged, nameError };
	};
	const setBusy = flag => {
		busy = flag;
		syncActionButtons();
	};
	const isTabForeground = tab => Boolean(tab && api.isForeground(tab));
	const waitTabIdle = async (tab, signal = null) => {
		for (let i = 0; i < 1500; i++) {
			if (signal?.aborted) throw new DOMException("已中止请求", "AbortError");
			if (!tab || tab.closed) {
				const err = new Error("文档标签已关闭");
				err.code = "TAB_CLOSED";
				throw err;
			}
			const fgBusy = isTabForeground(tab) && document.body.hasAttribute("data-busy");
			if (!tab.busy && !tab.editSwitching && !tab.editSwitchingSilent && !fgBusy) return;
			await abortableDelay(40, signal);
		}
		throw new Error("文档操作繁忙超时，请稍后重试");
	};
	const flashBox = (pageIndex, box, tab = api.getTab()) => {
		if (!isTabForeground(tab)) return;
		const shell = api.pageView.pageShell(pageIndex);
		const surface = shell?._surface;
		const page = tab?.state?.doc?.pages?.[pageIndex];
		if (!surface || !page || !box) return;
		const mark = document.createElement("div");
		mark.className = "ai-flash-box";
		const x = Math.max(0, Number(box.X ?? box.x) || 0), y = Math.max(0, Number(box.Y ?? box.y) || 0);
		const w = Math.max(4, Number(box.W ?? box.w ?? box.width) || 20), h = Math.max(4, Number(box.H ?? box.h ?? box.height) || 10);
		const drawW = Math.max(0, Math.min(page.width - x, w));
		const drawH = Math.max(0, Math.min(page.height - y, h));
		if (drawW <= 0 || drawH <= 0) return;
		Object.assign(mark.style, { left: `${x * api.mmToPx}px`, top: `${y * api.mmToPx}px`, width: `${drawW * api.mmToPx}px`, height: `${drawH * api.mmToPx}px` });
		surface.append(mark);
		window.setTimeout(() => mark.remove(), 1250);
	};
	const navigatePage = async (tab, pageIndex, box = null, highlight = false, explicit = false) => {
		if (!tab || tab.closed) return;
		const st = tab.state;
		const count = st?.doc?.pageCount || 0;
		if (count < 1) return;
		pageIndex = Math.max(0, Math.min(pageIndex, count - 1));
		if (!isTabForeground(tab)) {
			st.pageIndex = pageIndex;
			return;
		}
		if (!explicit && tab.aiBatch?.active) {
			tab.aiBatch.targetPage = pageIndex;
			return;
		}
		const normBox = box && typeof box === "object" ? {
			x: Number(box.X ?? box.x) || 0,
			y: Number(box.Y ?? box.y) || 0,
			w: Math.max(0, Number(box.W ?? box.w ?? box.width) || 0),
			h: Math.max(0, Number(box.H ?? box.h ?? box.height) || 0),
		} : null;
		const pairIdx = st.pageLayout > 1 ? api.pageView.pairPageIndex(st.pageIndex) : -1;
		const rendered = Boolean(api.pageView.pageShell(pageIndex)?.classList.contains("rendered"));
		const alreadyVisible = rendered && (st.pageIndex === pageIndex || pairIdx === pageIndex || api.pageView.isPageInViewport(pageIndex));
		if (explicit || !alreadyVisible) {
			if (st.pageIndex !== pageIndex || !rendered) {
				if (normBox && api.pageView.scrollToPageBox) {
					const openSeq = st.openSeq;
					const navigation = st.pageNavigation = { openSeq, index: pageIndex };
					let landed = false;
					try {
						api.pageView.scrollToPageBox(pageIndex, normBox);
						await api.renderPage(pageIndex, { scroll: false, navigation });
						if (tab.closed || !isTabForeground(tab) || openSeq !== st.openSeq) return;
						if (st.pageNavigation === navigation) st.pageNavigation = null;
						api.pageView.scrollToPageBox(pageIndex, normBox);
						landed = true;
					} finally {
						if (st.pageNavigation === navigation && (!landed || tab.closed || openSeq !== st.openSeq || st.pageIndex !== pageIndex)) {
							st.pageNavigation = null;
						}
					}
				} else {
					await api.renderPage(pageIndex);
				}
				if (tab.closed || !isTabForeground(tab)) return;
			} else if (normBox && api.pageView.scrollToPageBox) {
				api.pageView.scrollToPageBox(pageIndex, normBox);
			}
		} else if (normBox && api.pageView.scrollToPageBox) {
			if (st.pageIndex !== pageIndex) api.pageView.setCurrentPage?.(pageIndex);
			api.pageView.scrollToPageBox(pageIndex, normBox);
		}
		if (highlight && normBox) flashBox(pageIndex, normBox, tab);
	};
	const getSelectedObjects = (tab = api.getTab()) => {
		if (!isTabForeground(tab)) return [];
		const st = tab?.state;
		const fallbackPage = (st?.pageIndex || 0) + 1;
		return api.canvasEditor.selected
			? (api.canvasEditor.selected.items || [api.canvasEditor.selected]).map(it => ({
				id: it.id,
				type: it.type,
				kind: classifyPageObject(it),
				page: Number.isInteger(it.index) ? it.index + 1 : fallbackPage,
				x: roundMM(it.x),
				y: roundMM(it.y),
				width: roundMM(it.width),
				height: roundMM(it.height),
				text: it.text || "",
				...(it.barcode ? { barcode: formatBarcodeInfo(it.barcode) } : {}),
			}))
			: [];
	};
	const enableTabEditing = tab => {
		if (!tab || tab.closed || tab.state.editing) return Promise.resolve();
		if (tab.enableEditingPromise) return tab.enableEditingPromise;
		let task = null;
		let settled = false;
		task = (async () => {
			try {
				if (tab.closed || tab.state.editing) return;
				if (isTabForeground(tab)) {
					await api.toggleEditor({ silent: true });
					return;
				}
				const s = tab.state;
				if (!s.doc || !s.ready || s.exporting || tab.busy || tab.editPreparing || tab.editSwitching || tab.editSwitchingSilent) return;
				await api.waitLightEdit(tab);
				if (tab.closed || tab.state !== s || s.editing || tab.busy) return;
				if (isTabForeground(tab)) {
					await api.toggleEditor({ silent: true });
					return;
				}
				const orig = s.doc, src = s.ofdBytes, prev = s.editorInfo?.revision;
				let adopted = false, keepPending = false;
				tab.editSwitching = true;
				api.cancelReads(tab);
				api.setTabBusy(true, "", 0, "", tab);
				try {
					if (s.editorInfo && !s.editorSyncPending) {
						const synced = await api.callTab(tab, "ofdgoSetEditing", true);
						if (tab.closed || tab.state !== s) return;
						s.editing = true;
						if (s.doc && synced) Object.assign(s.doc, { attachments: synced.attachments || [], attachmentError: synced.attachmentError || "" });
					} else {
						const doc = api.normalizeDoc(await api.callTab(tab, "ofdgoEditDocument", s.pageIndex));
						if (tab.closed || s.doc !== orig) return;
						adopted = true;
						keepPending = Boolean(doc.pendingSource);
						tab.worker?.configurePages?.(null);
						tab.resources?.views?.clear();
						if (!s.editorInfo) s.editorViews.clear();
						if (!s.editorInfo || prev === s.savedRevision) s.savedRevision = doc.revision;
						Object.assign(s, {
							editorSyncPending: false, doc, editorInfo: api.editorInfo(doc), editing: true,
							ofdBytes: null, conversionWarnings: [], objectClipboardToken: null, styleClipboard: null,
							dirty: s.encryptionDirty || s.fontDirty || doc.revision !== s.savedRevision,
						});
						if (keepPending) Object.assign(s, { sourceComplete: false, pendingSourceRelease: src });
					}
					Object.assign(s, { selectObjects: true, panMode: false });
					api.clearCaches(s);
					tab.editSwitching = false;
					await api.refreshTab(tab);
					if (keepPending) api.finishSource(tab);
				} finally {
					if (adopted && !keepPending) await api.releaseSrc(src);
					tab.editSwitching = false;
					if (!tab.closed) {
						api.setTabBusy(false, "", 0, "", tab);
						if (isTabForeground(tab)) api.syncControls();
					}
				}
			} finally {
				settled = true;
				if (tab.enableEditingPromise === task) tab.enableEditingPromise = null;
			}
		})();
		if (!settled) tab.enableEditingPromise = task;
		return task;
	};
	const ensureEditing = async (tab = api.getTab(), signal = null) => {
		if (!tab || tab.closed) {
			const err = new Error("文档标签已关闭");
			err.code = "TAB_CLOSED";
			throw err;
		}
		const cur = tab.state;
		if (!cur.doc) throw new Error("未打开文档");
		if (cur.editing) {
			await waitTabIdle(tab, signal);
			return;
		}
		if (!cur.ready || cur.exporting) throw new Error("当前不可进入编辑");
		if (tab.enableEditingPromise) {
			await raceAbort(tab.enableEditingPromise, signal);
			await waitTabIdle(tab, signal);
			if (tab.state.editing) return;
		}
		await waitTabIdle(tab, signal);
		if (cur.editing) return;
		await raceAbort(Promise.resolve(enableTabEditing(tab)), signal);
		await waitTabIdle(tab, signal);
		if (!tab.state.editing) throw new Error("无法进入编辑");
	};
	const embeddedFontCache = new WeakMap();
	const getTabFontCache = tab => {
		const st = tab?.state;
		if (!st) return null;
		const openSeq = st.openSeq || 0;
		const docIdx = st.doc?.documentIndex || 0;
		const docVer = st.doc?.documentVersion || "";
		const revision = st.editorInfo?.revision ?? 0;
		let rec = embeddedFontCache.get(st);
		if (!rec || rec.openSeq !== openSeq || rec.docIdx !== docIdx || rec.docVer !== docVer) {
			rec = { openSeq, docIdx, docVer, map: new Map() };
			embeddedFontCache.set(st, rec);
		} else {
			for (const [k, v] of rec.map) {
				if (revision < (v.addedRevision ?? 0)) rec.map.delete(k);
			}
		}
		return rec.map;
	};
	const rememberEmbeddedFont = (tab, choiceKey, fontID, name = "") => {
		const key = String(choiceKey || "");
		const id = String(fontID || "").trim();
		if (!key || !id) return;
		const cache = getTabFontCache(tab);
		const addedRevision = tab?.state?.editorInfo?.revision ?? 0;
		if (cache) cache.set(key, { fontID: id, name: String(name || ""), addedRevision });
	};
	const collectAvailableFonts = tab => {
		const live = api.editorFonts();
		const fallback = tab?.state?.textFonts || [];
		const docEmbedded = (tab?.state?.doc?.fonts || [])
			.filter(f => f?.embedded && f.id)
			.map(f => ({ id: `embedded:${f.id}`, name: f.fontName || f.id, familyName: f.familyName || "", embedded: true, subset: Boolean(f.subset) }));
		const seen = new Set();
		const out = [];
		const push = f => {
			if (!f || f.disabled) return;
			const k = f.embedded ? `e:${f.id}` : `f:${f.id || f.postscriptName || f.fullName || f.name || ""}`;
			if (seen.has(k)) return;
			seen.add(k);
			out.push(f);
		};
		for (const f of docEmbedded) push(f);
		for (const f of live) if (!f?.embedded) push(f);
		for (const f of fallback) if (!f?.embedded) push(f);
		return out;
	};
	let fontCatalogQueried = false;
	const warmedFontTabs = new WeakSet();
	const collectDeclaredFonts = tab => {
		const base = collectAvailableFonts(tab);
		const docFonts = tab?.state?.doc?.fonts || [];
		if (!docFonts.length) return base;
		const seen = new Set(base.map(f => f.embedded ? `e:${f.id}` : `f:${f.id || f.postscriptName || f.fullName || f.name || ""}`));
		const out = base.slice();
		for (let i = 0; i < docFonts.length; i++) {
			const f = docFonts[i];
			if (!f || f.disabled || f.embedded) continue;
			const name = f.fontName || f.familyName || f.id || "";
			if (!name) continue;
			const k = `d:${name}`;
			if (seen.has(k)) continue;
			seen.add(k);
			out.push({ id: `declared:${f.id || name}`, name, familyName: f.familyName || "" });
		}
		return out;
	};
	const ensureFontCatalog = async (signal = null, targetTab = null) => {
		const tab = targetTab || api.getTab();
		const hasExternal = api.editorFonts().some(f => !f?.embedded);
		if (!fontCatalogQueried || !hasExternal) {
			await raceAbort(api.queryFonts(tab), signal).catch(err => { if (err?.name === "AbortError") throw err; });
			fontCatalogQueried = true;
		}
		if (tab && !warmedFontTabs.has(tab)) {
			warmedFontTabs.add(tab);
			api.warmFonts(tab);
		}
		return tab;
	};
	const listAvailableFonts = async (limit = 16, signal = null, targetTab = null, ensureCatalog = false) => {
		const tab = ensureCatalog ? await ensureFontCatalog(signal, targetTab) : (targetTab || api.getTab());
		return pickPromptFontNames(ensureCatalog ? collectAvailableFonts(tab) : collectDeclaredFonts(tab), limit);
	};
	const getContextPrompt = async (signal = null, targetTab = null) => {
		const tab = targetTab || api.getTab();
		const cur = tab?.state || api.getState();
		const fonts = pickPromptFontNames(collectDeclaredFonts(tab), 16);
		const otherTabs = typeof api.listOpenTabs === "function"
			? api.listOpenTabs().filter(t => t && t.id !== tab?.id)
			: [];
		return AI_PROMPTS.buildContextHeader(cur, fonts, !nativeHost && !fonts.length, getSelectedObjects(tab), controller.listAttachments(tab?.id), otherTabs);
	};
	const resolveFont = async (requested = "", options = {}, signal = null, targetTab = null) => {
		const tab = await ensureFontCatalog(signal, targetTab);
		const fonts = collectAvailableFonts(tab);
		const externals = fonts.filter(f => !f.embedded);
		const fullEmbedded = fonts.filter(f => f.embedded && !f.subset);
		const needBytes = Boolean(options?.needBytes);
		const tabCache = !needBytes ? getTabFontCache(tab) : null;
		let choice = null;
		if (requested) {
			choice = (!needBytes ? findFontChoice(fullEmbedded, requested, false) : null)
				|| findFontChoice(externals, requested)
				|| findFontChoice(fonts, requested);
		}
		if (choice && needBytes && choice.embedded) {
			const external = findFontChoice(externals, requested);
			if (external) choice = external;
		}
		if (!choice) {
			choice = tab.state.textFontInitialized ? (tab.state.textDefaults.fontChoice || null) : null;
			if (!choice) {
				for (const group of DEFAULT_FONT_FAMILIES) {
					for (const pref of group) {
						const hit = (!needBytes ? findFontChoice(fullEmbedded, pref, false) : null) || findFontChoice(externals, pref, false);
						if (hit) {
							choice = hit;
							break;
						}
					}
					if (choice) break;
				}
			}
			if (!choice) {
				for (const pref of FALLBACK_CHINESE_FONTS) {
					const hit = (!needBytes ? findFontChoice(fullEmbedded, pref, false) : null) || findFontChoice(externals, pref, false);
					if (hit) {
						choice = hit;
						break;
					}
				}
			}
			if (!choice) choice = (!needBytes ? fullEmbedded[0] : null) || externals[0] || (!needBytes ? fonts.find(f => f.embedded) : null) || fonts[0];
		}
		if (!choice) return { fontID: "", bytes: null, name: "", choiceKey: "" };
		if (choice.embedded && typeof choice.id === "string" && choice.id.startsWith("embedded:")) {
			const fontID = choice.id.slice(9);
			if (!needBytes) return { fontID, bytes: null, name: fontChoiceLabel(choice), choiceKey: choice.id };
			const loaded = await raceAbort(api.callWASM(tab, "ofdgoEditorFont", fontID, false), signal).catch(err => {
				if (err?.name === "AbortError") throw err;
				return null;
			});
			return { fontID, bytes: loaded?.bytes || null, name: fontChoiceLabel(choice), choiceKey: choice.id };
		}
		if (!choice.file && (choice.data || choice.source === "stored") && !choice.faces) {
			const faces = await raceAbort(api.probeFont(choice, tab), signal).catch(err => {
				if (err?.name === "AbortError") throw err;
				return null;
			});
			if (Array.isArray(faces) && faces.length) {
				const expanded = faces.map(face => ({ ...face, id: face.index ? `${choice.id}:${face.index}` : choice.id, name: choice.name, file: choice }));
				choice = (requested ? findFontChoice(expanded, requested) : null)
					|| expanded.find(f => !f.bold && !f.italic)
					|| expanded[0];
			}
		}
		const choiceKey = String(choice.id ?? choice.postscriptName ?? choice.key ?? choice.name ?? "");
		const label = fontChoiceLabel(choice);
		if (!needBytes && tabCache && choiceKey) {
			const cached = tabCache.get(choiceKey);
			const st = tab?.state;
			const docFonts = st?.doc?.fonts;
			const fontsStale = Boolean(tab?.aiBatch?.active || st?.doc?.detailsPending || st?.doc?.detailsUnchanged === false);
			const hasDocFont = Array.isArray(docFonts) && docFonts.some(f => f && String(f.id) === String(cached?.fontID));
			if (cached?.fontID && (hasDocFont || fontsStale)) {
				return { fontID: cached.fontID, bytes: null, name: cached.name || label, choiceKey };
			}
			if (cached) tabCache.delete(choiceKey);
		}
		if (!needBytes && fullEmbedded.length && label) {
			const sameEmbedded = findFontChoice(fullEmbedded, label, false);
			if (sameEmbedded && typeof sameEmbedded.id === "string" && sameEmbedded.id.startsWith("embedded:")) {
				const fontID = sameEmbedded.id.slice(9);
				if (tabCache && choiceKey) tabCache.set(choiceKey, { fontID, name: fontChoiceLabel(sameEmbedded) || label, addedRevision: tab?.state?.editorInfo?.revision ?? 0 });
				return { fontID, bytes: null, name: fontChoiceLabel(sameEmbedded) || label, choiceKey };
			}
		}
		const bytes = await raceAbort(api.readFont(choice, tab), signal);
		return { fontID: "", bytes, name: label, choiceKey };
	};
	const openTargetTab = async (from = api.getTab()) => {
		if (from && !from.closed && !from.state.doc) return from;
		if (!from || isTabForeground(from)) {
			await api.openEmptyTab();
			const target = api.getTab();
			if (target.state.doc) throw new Error("无法新建标签页");
			return target;
		}
		return api.addTab();
	};
	const createBlankDocument = async (title, width, height, fromTab = null, onTabReady = null) => {
		const w = Number.isFinite(width) && width > 20 ? width : 210, h = Number.isFinite(height) && height > 20 ? height : 297;
		const rawTitle = String(title || "").replace(/\s+/g, " ").trim();
		const docTitle = rawTitle || "未命名";
		const target = await openTargetTab(fromTab || api.getTab());
		if (onTabReady && target && target !== fromTab) onTabReady(target);
		await api.ensureEngine(target);
		const rawDoc = await api.callTab(target, "ofdgoCreateDocument", docTitle, w, h, target.state.renderAnnotations);
		const doc = api.normalizeDoc ? api.normalizeDoc(rawDoc) : rawDoc;
		if (!target.closed) {
			const safeBase = rawTitle
				? rawTitle.replace(/[\\/:*?"<>|\u0000-\u001f]+/g, "_").replace(/\.ofd$/i, "").replace(/^[.\s_]+|[.\s_]+$/g, "").slice(0, 32).trim() || "未命名"
				: "未命名";
			Object.assign(target.state, { fileName: `${safeBase}.ofd`, editing: true, editorInfo: api.editorInfo(doc), dirty: true, doc });
			if (isTabForeground(target)) await api.mountCreated(target, doc);
			else { api.clearCaches(target.state); await api.refreshTab(target); }
		}
		return { target, info: { title: docTitle, width: w, height: h, pageCount: doc.pageCount } };
	};
	const combineAbortSignals = (primary, secondary) => {
		if (!primary) return { signal: secondary || null, release: () => {} };
		if (!secondary) return { signal: primary, release: () => {} };
		if (typeof AbortSignal.any === "function") {
			return { signal: AbortSignal.any([primary, secondary]), release: () => {} };
		}
		const ctrl = new AbortController();
		const onPrimary = () => ctrl.abort(primary.reason);
		const onSecondary = () => ctrl.abort(secondary.reason);
		if (primary.aborted) {
			ctrl.abort(primary.reason);
			return { signal: ctrl.signal, release: () => {} };
		}
		if (secondary.aborted) {
			ctrl.abort(secondary.reason);
			return { signal: ctrl.signal, release: () => {} };
		}
		primary.addEventListener("abort", onPrimary, { once: true });
		secondary.addEventListener("abort", onSecondary, { once: true });
		return {
			signal: ctrl.signal,
			release: () => {
				primary.removeEventListener("abort", onPrimary);
				secondary.removeEventListener("abort", onSecondary);
			},
		};
	};
	const executeTool = async (name, args, ownerTab, signal = null, onTabChange = null, runtime = null) => {
		const tool = TOOL_MAP.get(name);
		if (!tool) throw new Error(`未知工具：${name}`);
		const assertOwnerAlive = () => {
			if (signal?.aborted) throw new DOMException("已中止请求", "AbortError");
			if (!ownerTab || ownerTab.closed) {
				const err = new Error("文档标签已关闭");
				err.code = "TAB_CLOSED";
				throw err;
			}
		};
		const ensureFullSourceFor = async (tab, opSignal) => {
			const st = tab?.state;
			if (!st || st.sourceComplete || (!st.sourceFormat && !st.doc?.pendingSource) || typeof api.finishSource !== "function") return;
			await raceAbort(Promise.resolve(api.finishSource(tab, true)), opSignal);
		};
		const withSourceTab = async (rawTabId, fn) => {
			assertOwnerAlive();
			const targetId = Number(rawTabId);
			if (!Number.isInteger(targetId) || targetId < 1) throw new Error(`无效的标签ID：${rawTabId}`);
			const targetTab = targetId === ownerTab.id
				? ownerTab
				: (typeof api.getTabById === "function" ? api.getTabById(targetId) : null);
			if (!targetTab || targetTab.closed || targetTab.releasing) throw new Error(`目标标签不存在或已关闭：#${targetId}`);
			if (!targetTab.state?.doc) throw new Error(`目标标签未打开文档：#${targetId}`);
			const openSeq = targetTab.state.openSeq;
			const tabName = targetTab.state.fileName || targetTab.state.doc.title || `标签${targetId}`;
			const watch = typeof api.watchTabReadSignal === "function"
				? api.watchTabReadSignal(targetTab, openSeq)
				: { signal: null, release: () => {} };
			const combined = combineAbortSignals(signal, watch.signal);
			const assertTargetAlive = () => {
				assertOwnerAlive();
				if (watch.signal?.aborted || targetTab.closed || targetTab.releasing) {
					const reason = typeof watch.signal?.reason === "string" && watch.signal.reason ? watch.signal.reason : "目标标签已关闭";
					throw new Error(`${reason}（${tabName}）`);
				}
				if (targetTab.state?.openSeq !== openSeq || !targetTab.state?.doc) {
					throw new Error(`目标标签文档已变更（${tabName}）`);
				}
			};
			const rejectWrite = () => { throw new Error("跨标签仅支持只读操作，无法修改其他标签"); };
			try {
				await waitTabIdle(targetTab, combined.signal);
				assertTargetAlive();
				const sourceCtx = {
					tab: targetTab,
					tabId: targetTab.id,
					tabName,
					isCrossTab: targetTab !== ownerTab,
					getState: () => {
						assertTargetAlive();
						return targetTab.state;
					},
					requireDoc: () => {
						assertTargetAlive();
						if (!targetTab.state.doc) throw new Error(`目标标签未打开文档（${tabName}）`);
						return targetTab.state;
					},
					ensureFullSource: async () => {
						assertTargetAlive();
						await ensureFullSourceFor(targetTab, combined.signal);
						assertTargetAlive();
					},
					readContent: id => {
						assertOwnerAlive();
						return runtime?.contentStore?.get(id) || null;
					},
					getBudget: () => runtime?.getBudget?.() || computeModelBudget(null),
					getSelectedObjects: () => (targetTab === ownerTab ? getSelectedObjects(ownerTab) : []),
					callWASM: (cmd, ...rest) => {
						assertTargetAlive();
						const call = api.callWASMSignal ? api.callWASMSignal(targetTab, combined.signal, cmd, ...rest) : api.callWASM(targetTab, cmd, ...rest);
						return raceAbort(call, combined.signal);
					},
					changeDocument: rejectWrite,
					ensureEditing: rejectWrite,
					createBlankDocument: rejectWrite,
					navigatePage: rejectWrite,
					recoverFont: () => Promise.resolve(null),
					rememberEmbeddedFont: () => {},
					listAvailableFonts: (limit = 16, ensureCatalog = false) => {
						assertTargetAlive();
						return listAvailableFonts(limit, combined.signal, targetTab, ensureCatalog);
					},
					resolveFont: rejectWrite,
					exportDocument: (format, indices = null, options = null) => {
						assertTargetAlive();
						if (typeof api.exportDocument !== "function") throw new Error("当前环境暂不支持自动导出");
						return raceAbort(api.exportDocument(targetTab, format, indices, { ...options, signal: combined.signal }), combined.signal);
					},
					callTool: (toolName, callArgs) => {
						assertTargetAlive();
						if (typeof api.callTool !== "function") throw new Error("当前环境暂不支持文档拼拆");
						return raceAbort(api.callTool(toolName, callArgs, { signal: combined.signal }), combined.signal);
					},
					getTabDocumentFile: async (options = null) => {
						assertTargetAlive();
						if (typeof api.getTabDocumentFile !== "function") throw new Error("当前环境暂不支持读取文档文件");
						try {
							return await raceAbort(api.getTabDocumentFile(targetTab, { ...options, signal: combined.signal }), combined.signal);
						} catch (err) {
							if (err?.name === "AbortError" && !combined.signal?.aborted) throw new Error("用户已取消操作");
							throw err;
						}
					},
					getAllOpenDocumentFiles: async (options = null) => {
						assertOwnerAlive();
						if (typeof api.getAllOpenDocumentFiles !== "function") throw new Error("当前环境暂不支持读取多标签文档");
						try {
							return await raceAbort(api.getAllOpenDocumentFiles({ ...options, signal }), signal);
						} catch (err) {
							if (err?.name === "AbortError" && !signal?.aborted) throw new Error("用户已取消操作");
							throw err;
						}
					},
					createTempDirectory: typeof api.createTempDirectory === "function" ? () => {
						assertOwnerAlive();
						return raceAbort(api.createTempDirectory(), combined.signal);
					} : null,
					removeTempDirectory: typeof api.removeTempDirectory === "function" ? dir => api.removeTempDirectory(dir) : null,
					downloadBytes: async (bytes, mime, fileName) => {
						assertOwnerAlive();
						if (typeof api.downloadBytes !== "function") throw new Error("当前环境暂不支持下载文件");
						if (!bytes?.byteLength) throw new Error("导出内容为空");
						try {
							await raceAbort(Promise.resolve(api.downloadBytes(bytes, mime, fileName, signal)), signal);
						} catch (err) {
							if (err?.name === "AbortError" && !signal?.aborted) throw new Error("用户已取消保存");
							throw err;
						}
					},
					downloadFile: async (file, mime, fileName) => {
						assertOwnerAlive();
						if (typeof api.downloadFile !== "function") throw new Error("当前环境暂不支持下载文件");
						if (!file) throw new Error("导出内容为空");
						try {
							await raceAbort(Promise.resolve(api.downloadFile(file, mime, fileName, signal)), signal);
						} catch (err) {
							if (err?.name === "AbortError" && !signal?.aborted) throw new Error("用户已取消保存");
							throw err;
						}
					},
					openBytesInTab: (bytes, mime, fileName, opts = null) => {
						assertOwnerAlive();
						if (typeof api.openBytesInTab !== "function") throw new Error("当前环境暂不支持打开文档");
						if (!bytes?.byteLength) throw new Error("导出内容为空");
						return raceAbort(api.openBytesInTab(bytes, mime, fileName, { background: !opts?.foreground && Boolean(controller.running) }), signal);
					},
					openFileInTab: (file, fileName, opts = null) => {
						assertOwnerAlive();
						if (typeof api.openFileInTab !== "function") throw new Error("当前环境暂不支持打开文档");
						if (!file) throw new Error("导出内容为空");
						const { onHandOff, ...rest } = opts || {};
						const task = api.openFileInTab(file, fileName, { ...rest, background: !rest.foreground && Boolean(controller.running) });
						onHandOff?.();
						return raceAbort(task, signal);
					},
					getAttachment: ref => controller.getAttachment(ref, ownerTab?.id),
					withSourceTab,
				};
				const res = await fn(sourceCtx);
				assertTargetAlive();
				return res;
			} catch (err) {
				if (signal?.aborted) throw new DOMException("已中止请求", "AbortError");
				if (ownerTab?.closed) {
					const closedErr = new Error("文档标签已关闭");
					closedErr.code = "TAB_CLOSED";
					throw closedErr;
				}
				if (watch.signal?.aborted || targetTab.closed || targetTab.releasing) {
					const reason = typeof watch.signal?.reason === "string" && watch.signal.reason ? watch.signal.reason : "目标标签已关闭";
					throw new Error(`${reason}（${tabName}）`);
				}
				if (targetTab.state?.openSeq !== openSeq) {
					throw new Error(`目标标签文档已变更（${tabName}）`);
				}
				throw err;
			} finally {
				combined.release();
				watch.release();
			}
		};
		const reqArgs = args || {};
		const hasExplicitTab = reqArgs.tabId !== undefined && reqArgs.tabId !== null && String(reqArgs.tabId).trim() !== "";
		if (hasExplicitTab) {
			const reqTabId = Number(reqArgs.tabId);
			if (!Number.isInteger(reqTabId) || reqTabId < 1) throw new Error(`无效的标签ID：${reqArgs.tabId}`);
			if (reqTabId !== ownerTab.id) {
				const rule = CROSS_TAB_TOOL_RULES[name];
				if (!rule || (rule.allow && !rule.allow(reqArgs))) {
					throw new Error("跨标签仅支持只读操作，写入仅作用于当前标签");
				}
				const out = await withSourceTab(reqTabId, sourceCtx => tool.run(sourceCtx, reqArgs));
				if (out && typeof out === "object") {
					const prefix = `标签${reqTabId}`;
					const curDetail = String(out.detail || "").trim();
					if (!curDetail) out.detail = prefix;
					else if (!curDetail.startsWith(prefix)) out.detail = `${prefix}、${curDetail}`;
				}
				return out;
			}
		}
		const scopedCtx = {
			getState: () => {
				assertOwnerAlive();
				return ownerTab.state;
			},
			requireDoc: () => {
				assertOwnerAlive();
				if (!ownerTab.state.doc) throw new Error("未打开文档");
				return ownerTab.state;
			},
			ensureFullSource: async () => {
				assertOwnerAlive();
				await ensureFullSourceFor(ownerTab, signal);
				assertOwnerAlive();
			},
			withSourceTab,
			readContent: id => {
				assertOwnerAlive();
				return runtime?.contentStore?.get(id) || null;
			},
			getBudget: () => runtime?.getBudget?.() || computeModelBudget(null),
			getSelectedObjects: () => getSelectedObjects(ownerTab),
			callWASM: (cmd, ...rest) => {
				assertOwnerAlive();
				const call = api.callWASMSignal ? api.callWASMSignal(ownerTab, signal, cmd, ...rest) : api.callWASM(ownerTab, cmd, ...rest);
				return raceAbort(call, signal);
			},
			changeDocument: async (cmd, ...rest) => {
				assertOwnerAlive();
				if (isTabForeground(ownerTab) && api.canvasEditor?.input && typeof api.canvasEditor.commitText === "function") {
					await raceAbort(Promise.resolve(api.canvasEditor.commitText()), signal);
					assertOwnerAlive();
				}
				await waitTabIdle(ownerTab, signal);
				assertOwnerAlive();
				try {
					const call = api.changeDocumentSignal ? api.changeDocumentSignal(ownerTab, signal, cmd, ...rest) : api.changeDocument(ownerTab, cmd, ...rest);
					return await raceAbort(call, signal);
				} catch (err) {
					throw formatMissingGlyphError(err);
				}
			},
			recoverFont: (id, text, item = null) => {
				assertOwnerAlive();
				if (typeof api.recoverFont !== "function") return Promise.resolve(null);
				return raceAbort(api.recoverFont(ownerTab, id, text, item), signal);
			},
			navigatePage: (pageIdx, box, hl, explicit = false) => {
				assertOwnerAlive();
				return raceAbort(navigatePage(ownerTab, pageIdx, box, hl, explicit), signal);
			},
			ensureEditing: async () => {
				assertOwnerAlive();
				await ensureEditing(ownerTab, signal);
				assertOwnerAlive();
			},
			listAvailableFonts: (limit = 16, ensureCatalog = false) => {
				assertOwnerAlive();
				return listAvailableFonts(limit, signal, ownerTab, ensureCatalog);
			},
			resolveFont: (requested = "", options = {}) => {
				assertOwnerAlive();
				return resolveFont(requested, options, signal, ownerTab);
			},
			rememberEmbeddedFont: (choiceKey, fontID, name = "") => {
				if (!ownerTab || ownerTab.closed) return;
				rememberEmbeddedFont(ownerTab, choiceKey, fontID, name);
			},
			createBlankDocument: async (title, width, height) => {
				assertOwnerAlive();
				const { info } = await raceAbort(createBlankDocument(title, width, height, ownerTab, target => {
					ownerTab = target;
					if (onTabChange) onTabChange(target);
				}), signal);
				return info;
			},
			exportDocument: (format, indices = null, options = null) => {
				assertOwnerAlive();
				if (typeof api.exportDocument !== "function") throw new Error("当前环境暂不支持自动导出");
				return raceAbort(api.exportDocument(ownerTab, format, indices, { ...options, signal }), signal);
			},
			callTool: (name, callArgs) => {
				assertOwnerAlive();
				if (typeof api.callTool !== "function") throw new Error("当前环境暂不支持文档拼拆");
				return raceAbort(api.callTool(name, callArgs, { signal }), signal);
			},
			getTabDocumentFile: async (options = null, tab = ownerTab) => {
				assertOwnerAlive();
				if (typeof api.getTabDocumentFile !== "function") throw new Error("当前环境暂不支持读取文档文件");
				try {
					return await raceAbort(api.getTabDocumentFile(tab, { ...options, signal }), signal);
				} catch (err) {
					if (err?.name === "AbortError" && !signal?.aborted) throw new Error("用户已取消操作");
					throw err;
				}
			},
			getAllOpenDocumentFiles: async (options = null) => {
				assertOwnerAlive();
				if (typeof api.getAllOpenDocumentFiles !== "function") throw new Error("当前环境暂不支持读取多标签文档");
				try {
					return await raceAbort(api.getAllOpenDocumentFiles({ ...options, signal }), signal);
				} catch (err) {
					if (err?.name === "AbortError" && !signal?.aborted) throw new Error("用户已取消操作");
					throw err;
				}
			},
			createTempDirectory: typeof api.createTempDirectory === "function" ? () => {
				assertOwnerAlive();
				return raceAbort(api.createTempDirectory(), signal);
			} : null,
			removeTempDirectory: typeof api.removeTempDirectory === "function" ? dir => api.removeTempDirectory(dir) : null,
			downloadBytes: async (bytes, mime, name) => {
				assertOwnerAlive();
				if (typeof api.downloadBytes !== "function") throw new Error("当前环境暂不支持下载文件");
				if (!bytes?.byteLength) throw new Error("导出内容为空");
				try {
					await raceAbort(Promise.resolve(api.downloadBytes(bytes, mime, name, signal)), signal);
				} catch (err) {
					if (err?.name === "AbortError" && !signal?.aborted) throw new Error("用户已取消保存");
					throw err;
				}
			},
			downloadFile: async (file, mime, name) => {
				assertOwnerAlive();
				if (typeof api.downloadFile !== "function") throw new Error("当前环境暂不支持下载文件");
				if (!file) throw new Error("导出内容为空");
				try {
					await raceAbort(Promise.resolve(api.downloadFile(file, mime, name, signal)), signal);
				} catch (err) {
					if (err?.name === "AbortError" && !signal?.aborted) throw new Error("用户已取消保存");
					throw err;
				}
			},
			openBytesInTab: (bytes, mime, name, opts = null) => {
				assertOwnerAlive();
				if (typeof api.openBytesInTab !== "function") throw new Error("当前环境暂不支持打开文档");
				if (!bytes?.byteLength) throw new Error("导出内容为空");
				return raceAbort(api.openBytesInTab(bytes, mime, name, { background: !opts?.foreground && Boolean(controller.running) }), signal);
			},
			openFileInTab: (file, name, opts = null) => {
				assertOwnerAlive();
				if (typeof api.openFileInTab !== "function") throw new Error("当前环境暂不支持打开文档");
				if (!file) throw new Error("导出内容为空");
				const { onHandOff, ...rest } = opts || {};
				const task = api.openFileInTab(file, name, { ...rest, background: !rest.foreground && Boolean(controller.running) });
				onHandOff?.();
				return raceAbort(task, signal);
			},
			getAttachment: ref => controller.getAttachment(ref, ownerTab?.id),
		};
		return tool.run(scopedCtx, args || {});
	};
	const controller = new AssistantController({
		metaTabs: ui.metaTabs,
		infoTab: ui.infoTab,
		assistantTab: ui.assistantTab,
		tabActions: ui.tabActions,
		infoContent: ui.infoContent,
		panel: ui.panel,
		form: ui.form,
		box: ui.box,
		attachments: ui.attachments,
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
		beginToolBatch: api.beginToolBatch,
		flushToolBatch: api.flushToolBatch,
		onInfoVisible: api.onInfoVisible,
		needsConfigHydration: () => api.isIntelligenceHydrated?.() === false || hasRedactedKeys(),
		ensureConfig: async () => {
			const missingKey = hasRedactedKeys();
			if (!missingKey && api.isIntelligenceHydrated?.() !== false) return true;
			const ok = Boolean(await api.ensureIntelligenceConfig?.(missingKey));
			return ok && api.isIntelligenceHydrated?.() !== false && !hasRedactedKeys();
		},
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
			const needsHydrate = api.isIntelligenceHydrated?.() === false || hasRedactedKeys();
			if (needsHydrate && !await ensureHydratedConfig()) return;
			const { next, applyCache } = needsHydrate
				? { next: window.ofdgoConfig.normalizeIntelligence(settings), applyCache: null }
				: readFromControls();
			const name = uniqueProfileName(preset.label, next.profiles);
			next.profiles = [...next.profiles, { name, protocol: preset.protocol, endpoint: preset.endpoint, key: "", model: "" }];
			next.current = name;
			resetKeyMask();
			if (await applySettings(next, true, applyCache)) api.setStatus("已新增", false);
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
		const targetName = getActiveProfile(settings)?.name || "";
		if (api.isIntelligenceHydrated?.() === false || hasRedactedKeys()) {
			if (!await ensureHydratedConfig()) return;
		}
		const next = window.ofdgoConfig.normalizeIntelligence(settings);
		const active = (targetName && next.profiles.find(p => p.name === targetName)) || getActiveProfile(next);
		if (!active) return;
		const remain = next.profiles.filter(p => p.name !== active.name);
		next.profiles = remain;
		next.current = remain.length ? remain[0].name : "";
		resetKeyMask();
		if (await applySettings(next, true, saved => {
			controller.cachedModels.delete(active.name);
			controller.modelLimits.delete(active.name);
			persistModelCache(saved.profiles);
		})) {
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
		const res = await commitControls("key");
		if (res.saved && !res.nameError) api.setStatus("已清空", false);
	});
	ui.protocol.addEventListener("change", async () => {
		hideMenu(ui.modelMenu);
		if (api.isIntelligenceHydrated?.() === false || hasRedactedKeys()) {
			const intent = captureControlIntent("protocol");
			if (!await ensureHydratedConfig()) return;
			restoreControlIntent(intent);
		}
		const { next, nameError, applyCache } = readFromControls();
		const active = getActiveProfile(next);
		if (!active) return;
		if (!active.endpoint && active.protocol === "gemini") {
			next.profiles = next.profiles.map(p => p.name === active.name ? { ...p, endpoint: GEMINI_ENDPOINT } : p);
		}
		if (await applySettings(next, true, applyCache)) api.setStatus(nameError || "", false);
	});
	for (const radio of ui.section.querySelectorAll('input[type="radio"]')) {
		radio.addEventListener("change", () => {
			api.setStatus("", false);
			void commitControls("enabled");
		});
	}
	for (const [field, input] of [["providerName", ui.providerName], ["endpoint", ui.endpoint], ["key", ui.key], ["model", ui.model]]) {
		input.addEventListener("input", () => {
			syncActionButtons();
			if (input === ui.model && ui.modelMenu.matches(":popover-open")) openModelMenu(ui.model.value);
		});
		input.addEventListener("change", () => void commitControls(field));
		input.addEventListener("keydown", event => {
			if (event.key === "Enter" && !event.isComposing) {
				event.preventDefault();
				event.stopPropagation();
				hideMenu(ui.providerMenu);
				hideMenu(ui.modelMenu);
				void commitControls(field);
			}
		});
	}
	ui.modelsButton.addEventListener("click", async () => {
		if (busy) return;
		if (!await ensureHydratedConfig()) return;
		const res = await commitControls();
		if (!res.saved || res.hostChanged || res.nameError) return;
		const active = getActiveProfile(settings);
		if (!active) return;
		const targetName = active.name;
		const fetchSignal = typeof AbortSignal !== "undefined" && typeof AbortSignal.timeout === "function"
			? AbortSignal.timeout(MODEL_FETCH_TIMEOUT_MS)
			: undefined;
		setBusy(true);
		api.setStatus("正在拉取", true);
		try {
			const { models, limits, filteredCount } = await fetchAIModels(active.protocol, active, fetchSignal);
			if (settings.profiles.some(p => p.name === targetName)) {
				controller.cachedModels.set(targetName, models);
				if (limits.size) controller.modelLimits.set(targetName, limits);
				else controller.modelLimits.delete(targetName);
				persistModelCache(settings.profiles);
				syncControls();
				if (getActiveProfile(settings)?.name === targetName && !getActiveProfile(settings)?.model && models.length) openModelMenu("");
			}
			api.setStatus(models.length ? `已获取${models.length}项` : (filteredCount > 0 ? "无120K以上模型" : "无模型"), false);
		} catch (err) {
			api.reportError(err);
		} finally {
			setBusy(false);
		}
	});
	ui.testButton.addEventListener("click", async () => {
		if (busy) return;
		if (!await ensureHydratedConfig()) return;
		const res = await commitControls();
		if (!res.saved || res.hostChanged || res.nameError) return;
		const active = getActiveProfile(settings);
		if (!active || !active.model) return;
		const testSignal = typeof AbortSignal !== "undefined" && typeof AbortSignal.timeout === "function"
			? AbortSignal.timeout(MODEL_FETCH_TIMEOUT_MS)
			: undefined;
		setBusy(true);
		api.setStatus("正在测试", true);
		try {
			const ms = await testAIConnection(active.protocol, active, testSignal);
			api.setStatus(`连接正常 · ${ms} ms`, false);
		} catch (err) {
			api.reportError(err);
		} finally {
			setBusy(false);
		}
	});
	if (!nativeHost) {
		void applySettings(window.ofdgoConfig.read().intelligence, false);
		window.addEventListener("storage", event => {
			if (event.key === MODELS_KEY || event.key === MODEL_LIMITS_KEY || event.key === null) {
				controller.cachedModels = loadCachedModels();
				controller.modelLimits = loadCachedModelLimits();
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
		switchSession: id => controller.switchTab(id),
		dropSession: id => controller.dropTab(id),
		isProtectedTab: tab => Boolean(tab && controller.isTabProtected(tab.id)),
		hideTip: () => controller.hideMetricsTip(),
	};
}
