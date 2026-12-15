import { SVG_NAMESPACE, CanvasEditor, canEditObject, editTextValue, richTextModel, richTextAlignment, richTextLayout, fontFaceStyle, missingGlyphMessage, objectEditReason, selectedText, lineShape, selectionBounds, pagePoint } from "./ofdgo_edit.js";
import { FontManager, FontPicker, SizePicker, parseTextSizePoints } from "./ofdgo_font.js";
import { nativeHost, createEngineWorker, engineLimits, documentBytes, saveFilePicker, directoryPicker } from "./ofdgo_host.js";
import { PrintDialog } from "./ofdgo_print.js";
import { createTableController } from "./ofdgo_table.js";
import { DocumentDialogs, SelectPicker, VirtualList, randomID, setInputFiles } from "./ofdgo_util.js";
import { MM_TO_PX, SCROLL_SEGMENT_SIZE, createPageView, createCacheMaps } from "./ofdgo_view.js";

const COMPACT_LAYOUT = window.matchMedia("(max-width: 900px)");
const DEFAULT_IMAGE_DPI = 300;
const SEARCH_MATCH_LIMIT = 10000;
const PAGE_SELECT_LIMIT = 1000;
const OBJECT_CLIPBOARD_TYPE = "application/x-ofdgo-objects";
const RESOURCE_KINDS = [["Font", "字体"], ["Image", "图片"], ["Audio", "音频"], ["Video", "视频"], ["Attachment", "附件"], ["ColorSpace", "色彩"], ["DrawParam", "样式"]];
const SETTINGS_KINDS = [["bookmarks", "书签"], ["actions", "动作"], ["templates", "模板"], ["layers", "图层"], ["permissions", "权限"], ["vPreferences", "视图"], ["extensions", "扩展"]];
const PAGE_MODE_OPTIONS = [["None", "默认"], ["FullScreen", "全屏"], ["UseOutlines", "大纲"], ["UseThumbs", "缩略"], ["UseBookmarks", "书签"], ["UseLayers", "图层"], ["UseAttatchs", "附件"], ["UseCustomTags", "标引"]];
const PAGE_LAYOUT_OPTIONS = [["OneColumn", "单列连续"], ["OnePage", "单页显示"], ["TwoColumnL", "双列靠左"], ["TwoColumnR", "双列靠右"], ["TwoPageL", "双页靠左"], ["TwoPageR", "双页靠右"]];
const TAB_DISPLAY_OPTIONS = [["DocTitle", "文档标题"], ["FileName", "文件名称"]];
const ZOOM_MODE_OPTIONS = [["Default", "默认"], ["FitWidth", "适宽"], ["FitHeight", "适高"], ["FitRect", "区域"], ["Custom", "比例"]];
const INFO_FIELDS = ["docId", "title", "author", "subject", "abstract", "creationDate", "modDate", "docUsage", "cover", "creator", "creatorVersion"];
const SAVE_DOCUMENT_FORMATS = [
	{ value: "ofd", label: "OFD", extension: "ofd", mime: "application/ofd" },
	{ value: "pdf", label: "PDF", extension: "pdf", mime: "application/pdf" },
	{ value: "xps", label: "XPS", extension: "xps", mime: "application/vnd.ms-xpsdocument" },
	{ value: "oxps", label: "OXPS", extension: "oxps", mime: "application/oxps" },
];
const STATUS = {
	ready: "选择 OFD、PDF、XPS 文件",
	opening: "正在打开文档",
	engine: "正在准备引擎",
	recovering: "正在恢复引擎",
	fonts: "正在匹配字体",
	exporting: "正在导出文档",
	pageExporting: "正在导出单页",
};
const wasmRequests = new Map();
const WASM_CALL_OPTIONS = Symbol("wasmCallOptions");
const searchMarkedSurfaces = new Set();
const activeRegionMarks = new Set();
const locatedAnnotationNotes = new Set();
let lastPageDigits = 0;
const metaContents = new WeakMap();
const pageIndexes = new WeakMap();
const sparsePagesMeta = new WeakMap();
const batch = { items: [], formats: [], running: false, canceled: false, workers: new Set(), requests: new Map(), sequence: 0, progress: null, jobs: [], activeJobs: new Set(), counts: { completed: 0, done: 0, failed: 0 }, progressFrame: 0, renderFrame: 0, range: [-1, -1], rowHeight: 56, credentialType: "password", credentials: Promise.resolve() };
const batchElements = Object.fromEntries(["Button", "Panel", "Form", "Input", "Add", "Clear", "Count", "Format", "Compression", "FontRow", "FontMode", "Destination", "DPIRow", "DPI", "DPIValue", "List", "Empty", "Progress", "ProgressBar", "Status", "Close", "Cancel", "Start"].map(name => [name, document.querySelector(`#convert${name}`)]));
const fontBinding = { font: null, choices: [], sequence: 0 };
const fontBindingElements = Object.fromEntries(["Panel", "Form", "Title", "Name", "SourceRow", "Source", "File", "Hint", "Status", "Cancel", "Submit"].map(name => [name, document.querySelector(`#fontBinding${name}`)]));
const resourceElements = Object.fromEntries(["ManageButton", "Panel", "Form", "Tabs", "List", "Empty", "Reference", "ReferenceGroup", "Actions", "Add", "Preview", "Export", "Rename", "Replace", "Delete", "Locate", "Close", "Binding", "BindingActions", "Page", "Object", "Pick", "Bind", "Unbind", "Viewer", "Status", "File"].map(name => [name, document.querySelector(`#resource${name}`)]));
const settingsElements = Object.fromEntries(["Button", "Panel", "Form", "Title", "Tabs", "Context", "Content", "Actions", "Status"].map(name => [name, document.querySelector(`#settings${name}`)]));
const invoiceDocuments = new WeakMap();
const invoiceReferenceStandard = "http://www.ofdspec.org/2016";
const createPaperSizes = { a4: [210, 297], a3: [297, 420], a5: [148, 210] };
const sealPosition = Object.fromEntries(["Layer", "Stamp", "Image"].map(name => [name, document.querySelector(`#signPosition${name}`)]));
const workspace = { tabs: [], active: null, sequence: 0, nextID: 0, switching: false, closing: false, objectClipboard: null, textClipboard: null, batchCredentials: null };
let compatibilitySettings = loadCompatibilitySettings();
let compatibilitySyncQueue = Promise.resolve();
const credentialWaiters = [];
const el = {
	app: document.querySelector(".app"),
	appearanceButton: document.querySelector("#appearanceButton"),
	appearancePanel: document.querySelector("#appearancePanel"),
	appearanceProgress: document.querySelector("#appearanceProgress"),
	appearanceSpinner: document.querySelector("#appearanceSpinner"),
	appearanceStatus: document.querySelector("#appearanceStatus"),
	printButton: document.querySelector("#printButton"),
	printPanel: document.querySelector("#printPanel"),
	documentTitleBar: document.querySelector("#documentTitleBar"),
	documentTabs: document.querySelector("#documentTabs"),
	documentNewTab: document.querySelector("#documentNewTab"),
	aboutButton: document.querySelector("#aboutButton"),
	aboutPanel: document.querySelector("#aboutPanel"),
	aboutVersion: document.querySelector("#aboutVersion"),
	compatibilitySection: document.querySelector("#compatibilitySection"),
	compatibilityStampOpacity: document.querySelector("#compatibilityStampOpacity"),
	associationSection: document.querySelector("#associationSection"),
	associationCategory: document.querySelector("#associationCategory"),
	printerSection: document.querySelector("#printerSection"),
	printerCategory: document.querySelector("#printerCategory"),
	printerNotice: document.querySelector("#printerNotice"),
	printerState: document.querySelector("#printerState"),
	printerSystemRow: document.querySelector("#printerSystemRow"),
	printerSystemState: document.querySelector("#printerSystemState"),
	printerInstallButton: document.querySelector("#printerInstallButton"),
	printerUninstallButton: document.querySelector("#printerUninstallButton"),
	printerListenAddr: document.querySelector("#printerListenAddr"),
	printerLocalButton: document.querySelector("#printerLocalButton"),
	printerAllButton: document.querySelector("#printerAllButton"),
	printerOutputState: document.querySelector("#printerOutputState"),
	signButton: document.querySelector("#signButton"),
	signPanel: document.querySelector("#signPanel"),
	signForm: document.querySelector("#signForm"),
	signCertificate: document.querySelector("#signCertificate"),
	signKey: document.querySelector("#signKey"),
	signKeyPassword: document.querySelector("#signKeyPassword"),
	signRoots: document.querySelector("#signRoots"),
	signIntermediates: document.querySelector("#signIntermediates"),
	signSeal: document.querySelector("#signSeal"),
	signPlacementFields: document.querySelector("#signPlacementFields"),
	signPlacement: document.querySelector("#signPlacement"),
	signPages: document.querySelector("#signPages"),
	signX: document.querySelector("#signX"),
	signY: document.querySelector("#signY"),
	signWidth: document.querySelector("#signWidth"),
	signHeight: document.querySelector("#signHeight"),
	signMode: document.querySelector("#signMode"),
	signLock: document.querySelector("#signLock"),
	signPrepareAllRow: document.querySelector("#signPrepareAllRow"),
	signPrepareAll: document.querySelector("#signPrepareAll"),
	signEncryptionFields: document.querySelector("#signEncryptionFields"),
	signEncryptionType: document.querySelector("#signEncryptionType"),
	signEncryptionUserRow: document.querySelector("#signEncryptionUserRow"),
	signEncryptionUser: document.querySelector("#signEncryptionUser"),
	signEncryptionPasswordRow: document.querySelector("#signEncryptionPasswordRow"),
	signEncryptionPassword: document.querySelector("#signEncryptionPassword"),
	signEncryptionConfirmRow: document.querySelector("#signEncryptionConfirmRow"),
	signEncryptionConfirm: document.querySelector("#signEncryptionConfirm"),
	signEncryptionCertificatesRow: document.querySelector("#signEncryptionCertificatesRow"),
	signEncryptionCertificates: document.querySelector("#signEncryptionCertificates"),
	signStatus: document.querySelector("#signStatus"),
	signCancel: document.querySelector("#signCancel"),
	verifyButton: document.querySelector("#verifyButton"),
	verifyPanel: document.querySelector("#verifyPanel"),
	verifyForm: document.querySelector("#verifyForm"),
	verifyRoots: document.querySelector("#verifyRoots"),
	verifyCerts: document.querySelector("#verifyCerts"),
	verifyTimeRoots: document.querySelector("#verifyTimeRoots"),
	verifyTokens: document.querySelector("#verifyTokens"),
	verifyCRLs: document.querySelector("#verifyCRLs"),
	verifyOCSP: document.querySelector("#verifyOCSP"),
	verifyTime: document.querySelector("#verifyTime"),
	verifyRequireTime: document.querySelector("#verifyRequireTime"),
	verifyRequireRevocation: document.querySelector("#verifyRequireRevocation"),
	verifyStatus: document.querySelector("#verifyStatus"),
	verifyCancel: document.querySelector("#verifyCancel"),
	securityPanel: document.querySelector("#securityPanel"),
	securityEncryption: document.querySelector("#securityEncryption"),
	securityMethod: document.querySelector("#securityMethod"),
	securityMethodRow: document.querySelector("#securityMethodRow"),
	securityScheme: document.querySelector("#securityScheme"),
	securitySchemeRow: document.querySelector("#securitySchemeRow"),
	encryptSaveButton: document.querySelector("#encryptSaveButton"),
	credentialsPanel: document.querySelector("#credentialsPanel"),
	credentialsFileRow: document.querySelector("#credentialsFileRow"),
	credentialsFile: document.querySelector("#credentialsFile"),
	credentialsType: document.querySelector("#credentialsType"),
	credentialsTypeRow: document.querySelector("#credentialsTypeRow"),
	credentialsUserRow: document.querySelector("#credentialsUserRow"),
	credentialsPasswordRow: document.querySelector("#credentialsPasswordRow"),
	credentialsCertificateRow: document.querySelector("#credentialsCertificateRow"),
	credentialsKeyRow: document.querySelector("#credentialsKeyRow"),
	credentialsCertificate: document.querySelector("#credentialsCertificate"),
	credentialsKey: document.querySelector("#credentialsKey"),
	credentialsKeyPassword: document.querySelector("#credentialsKeyPassword"),
	credentialsKeyPasswordRow: document.querySelector("#credentialsKeyPasswordRow"),
	credentialsForm: document.querySelector("#credentialsForm"),
	credentialsUser: document.querySelector("#credentialsUser"),
	credentialsPassword: document.querySelector("#credentialsPassword"),
	credentialsStatus: document.querySelector("#credentialsStatus"),
	credentialsCancel: document.querySelector("#credentialsCancel"),
	encryptionPanel: document.querySelector("#encryptionPanel"),
	encryptionForm: document.querySelector("#encryptionForm"),
	encryptionKeep: document.querySelector("#encryptionKeep"),
	encryptionCurrentRow: document.querySelector("#encryptionCurrentRow"),
	encryptionCurrent: document.querySelector("#encryptionCurrent"),
	encryptionChange: document.querySelector("#encryptionChange"),
	encryptionCancel: document.querySelector("#encryptionCancel"),
	encryptionSubmit: document.querySelector("#encryptionSubmit"),
	encryptionStatus: document.querySelector("#encryptionStatus"),
	encryptionType: document.querySelector("#encryptionType"),
	encryptionUserRow: document.querySelector("#encryptionUserRow"),
	encryptionPasswordRow: document.querySelector("#encryptionPasswordRow"),
	encryptionConfirmRow: document.querySelector("#encryptionConfirmRow"),
	encryptionCertificatesRow: document.querySelector("#encryptionCertificatesRow"),
	encryptionCertificates: document.querySelector("#encryptionCertificates"),
	encryptionUser: document.querySelector("#encryptionUser"),
	encryptionPassword: document.querySelector("#encryptionPassword"),
	encryptionConfirm: document.querySelector("#encryptionConfirm"),
	ofdInput: document.querySelector("#ofdInput"),
	ofdButton: document.querySelector("#ofdButton"),
	closeButton: document.querySelector("#closeButton"),
	confirmPanel: document.querySelector("#confirmPanel"),
	confirmMessage: document.querySelector("#confirmPanel .confirm-message"),
	closePanel: document.querySelector("#closePanel"),
	closeTitle: document.querySelector("#closePanel .form-title"),
	closeMessage: document.querySelector("#closePanel .confirm-message"),
	newButton: document.querySelector("#newButton"),
	editButton: document.querySelector("#editButton"),
	editNotice: document.querySelector("#editNotice"),
	editorTools: document.querySelector("#editorTools"),
	selectObjectButton: document.querySelector("#selectObjectButton"),
	deleteObjectButton: document.querySelector("#deleteObjectButton"),
	editObjectButton: document.querySelector("#editObjectButton"),
	copyObjectButton: document.querySelector("#copyObjectButton"),
	objectOrder: document.querySelector("#objectOrder"),
	objectAlign: document.querySelector("#objectAlign"),
	objectDistribute: document.querySelector("#objectDistribute"),
	objectRotate: document.querySelector("#objectRotate"),
	objectFlip: document.querySelector("#objectFlip"),
	imageFit: document.querySelector("#imageFit"),
	cropImageButton: document.querySelector("#cropImageButton"),
	saveImageButton: document.querySelector("#saveImageButton"),
	resetCropButton: document.querySelector("#resetCropButton"),
	multiSelectButton: document.querySelector("#multiSelectButton"),
	textWrap: document.querySelector("#textWrap"),
	textLineHeight: document.querySelector("#textLineHeight"),
	textSpacing: document.querySelector("#textSpacing"),
	textFont: document.querySelector("#textFont"),
	textFontToggle: document.querySelector("#textFontToggle"),
	textFontList: document.querySelector("#textFontList"),
	paragraphButton: document.querySelector("#paragraphButton"),
	infoButton: document.querySelector("#infoButton"),
	documentSelect: document.querySelector("#documentSelect"),
	documentManageButton: document.querySelector("#documentManageButton"),
	invoiceButton: document.querySelector("#invoiceButton"),
	documentPanel: document.querySelector("#documentPanel"),
	documentForm: document.querySelector("#documentForm"),
	documentList: document.querySelector("#documentList"),
	documentStatus: document.querySelector("#documentStatus"),
	documentClose: document.querySelector("#documentClose"),
	documentRow: document.querySelector("#documentRow"),
	documentAddButton: document.querySelector("#documentAddButton"),
	documentImportButton: document.querySelector("#documentImportButton"),
	documentDeleteButton: document.querySelector("#documentDeleteButton"),
	documentUpButton: document.querySelector("#documentUpButton"),
	documentDownButton: document.querySelector("#documentDownButton"),
	versionManageButton: document.querySelector("#versionManageButton"),
	versionTitle: document.querySelector("#versionTitle"),
	versionNameRow: document.querySelector("#versionNameRow"),
	versionActions: document.querySelector("#versionActions"),
	versionPanel: document.querySelector("#versionPanel"),
	versionForm: document.querySelector("#versionForm"),
	versionNotice: document.querySelector("#versionNotice"),
	versionList: document.querySelector("#versionList"),
	versionName: document.querySelector("#versionName"),
	versionStatus: document.querySelector("#versionStatus"),
	versionAdd: document.querySelector("#versionAdd"),
	versionRename: document.querySelector("#versionRename"),
	versionDefault: document.querySelector("#versionDefault"),
	versionDelete: document.querySelector("#versionDelete"),
	versionSelect: document.querySelector("#versionSelect"),
	versionExport: document.querySelector("#versionExport"),
	versionClose: document.querySelector("#versionClose"),
	infoPanel: document.querySelector("#infoPanel"),
	infoForm: document.querySelector("#infoForm"),
	infoDocId: document.querySelector("#infoDocId"),
	infoTitle: document.querySelector("#infoTitle"),
	infoAuthor: document.querySelector("#infoAuthor"),
	infoSubject: document.querySelector("#infoSubject"),
	infoAbstract: document.querySelector("#infoAbstract"),
	infoCreationDate: document.querySelector("#infoCreationDate"),
	infoModDate: document.querySelector("#infoModDate"),
	infoDocUsage: document.querySelector("#infoDocUsage"),
	infoCover: document.querySelector("#infoCover"),
	infoKeywordRows: document.querySelector("#infoKeywordRows"),
	infoKeywordAdd: document.querySelector("#infoKeywordAdd"),
	infoCreator: document.querySelector("#infoCreator"),
	infoCreatorVersion: document.querySelector("#infoCreatorVersion"),
	infoCustomRows: document.querySelector("#infoCustomRows"),
	infoCustomAdd: document.querySelector("#infoCustomAdd"),
	infoCancel: document.querySelector("#infoCancel"),
	infoStatus: document.querySelector("#infoStatus"),
	paragraphPanel: document.querySelector("#paragraphPanel"),
	paragraphForm: document.querySelector("#paragraphForm"),
	paragraphCancel: document.querySelector("#paragraphCancel"),
	paragraphStatus: document.querySelector("#paragraphStatus"),
	leftIndent: document.querySelector("#leftIndent"),
	rightIndent: document.querySelector("#rightIndent"),
	firstLineIndent: document.querySelector("#firstLineIndent"),
	importPanel: document.querySelector("#importPanel"),
	importTitle: document.querySelector("#importTitle"),
	importForm: document.querySelector("#importForm"),
	importFile: document.querySelector("#importFile"),
	importRange: document.querySelector("#importRange"),
	importPagesRow: document.querySelector("#importPagesRow"),
	importPages: document.querySelector("#importPages"),
	importPagesLabel: document.querySelector("#importPagesLabel"),
	importDocuments: document.querySelector("#importDocuments"),
	importPosition: document.querySelector("#importPosition"),
	importPositionRow: document.querySelector("#importPositionRow"),
	importOutlinesRow: document.querySelector("#importOutlinesRow"),
	importOutlines: document.querySelector("#importOutlines"),
	importStatus: document.querySelector("#importStatus"),
	importCancel: document.querySelector("#importCancel"),
	importSubmit: document.querySelector("#importSubmit"),
	textSize: document.querySelector("#textSize"),
	textSizeToggle: document.querySelector("#textSizeToggle"),
	textSizeList: document.querySelector("#textSizeList"),
	textHighlight: document.querySelector("#textHighlight"),
	textColorButton: document.querySelector("#textColorButton"),
	textColor: document.querySelector("#textColor"),
	textReflow: document.querySelector("#textReflow"),
	drawLineButton: document.querySelector("#drawLineButton"),
	arrowButton: document.querySelector("#arrowButton"),
	arrowTool: document.querySelector("#arrowTool"),
	shapeButton: document.querySelector("#shapeButton"),
	shapeTool: document.querySelector("#shapeTool"),
	insertTableButton: document.querySelector("#insertTableButton"),
	tableGridPopover: document.querySelector("#tableGridPopover"),
	tableGridSize: document.querySelector("#tableGridSize"),
	tableGridMatrix: document.querySelector("#tableGridMatrix"),
	tableGridCustom: document.querySelector("#tableGridCustom"),
	editorImageGroup: document.querySelector("#editorImageGroup"),
	editorTableGroup: document.querySelector("#editorTableGroup"),
	tableRowCol: document.querySelector("#tableRowCol"),
	tableMergeButton: document.querySelector("#tableMergeButton"),
	tableBorder: document.querySelector("#tableBorder"),
	tableAlign: document.querySelector("#tableAlign"),
	tableSettingsButton: document.querySelector("#tableSettingsButton"),
	tablePanel: document.querySelector("#tablePanel"),
	tableForm: document.querySelector("#tableForm"),
	tablePanelTitle: document.querySelector("#tablePanelTitle"),
	tableRowsInput: document.querySelector("#tableRowsInput"),
	tableColsInput: document.querySelector("#tableColsInput"),
	tableHeightMode: document.querySelector("#tableHeightMode"),
	tablePadV: document.querySelector("#tablePadV"),
	tablePadH: document.querySelector("#tablePadH"),
	tableHeaderCheck: document.querySelector("#tableHeaderCheck"),
	tablePresetSelect: document.querySelector("#tablePresetSelect"),
	tableStatus: document.querySelector("#tableStatus"),
	tableCancel: document.querySelector("#tableCancel"),
	tableSubmit: document.querySelector("#tableSubmit"),
	tableBorderPanel: document.querySelector("#tableBorderPanel"),
	tableBorderForm: document.querySelector("#tableBorderForm"),
	tableBorderStyle: document.querySelector("#tableBorderStyle"),
	tableBorderWidth: document.querySelector("#tableBorderWidth"),
	tableBorderColor: document.querySelector("#tableBorderColor"),
	tableBorderPreview: document.querySelector("#tableBorderPreview"),
	tableBorderStatus: document.querySelector("#tableBorderStatus"),
	tableBorderCancel: document.querySelector("#tableBorderCancel"),
	tableBorderSubmit: document.querySelector("#tableBorderSubmit"),
	eraseButton: document.querySelector("#eraseButton"),
	eraseMode: document.querySelector("#eraseMode"),
	shapeFill: document.querySelector("#shapeFill"),
	shapeFillLabel: document.querySelector("#shapeFillLabel"),
	shapeFillColor: document.querySelector("#shapeFillColor"),
	shapeStroke: document.querySelector("#shapeStroke"),
	shapeStrokeLabel: document.querySelector("#shapeStrokeLabel"),
	shapeStrokeColor: document.querySelector("#shapeStrokeColor"),
	shapeWidth: document.querySelector("#shapeWidth"),
	shapeGroupTitle: document.querySelector("#shapeGroupTitle"),
	undoButton: document.querySelector("#undoButton"),
	redoButton: document.querySelector("#redoButton"),
	insertTextButton: document.querySelector("#insertTextButton"),
	insertImageButton: document.querySelector("#insertImageButton"),
	addPageButton: document.querySelector("#addPageButton"),
	copyPageButton: document.querySelector("#copyPageButton"),
	deletePageButton: document.querySelector("#deletePageButton"),
	movePagePrevButton: document.querySelector("#movePagePrevButton"),
	movePageNextButton: document.querySelector("#movePageNextButton"),
	pageSettingsButton: document.querySelector("#pageSettingsButton"),
	batchPagesButton: document.querySelector("#batchPagesButton"),
	batchPagesPanel: document.querySelector("#batchPagesPanel"),
	batchPagesForm: document.querySelector("#batchPagesForm"),
	batchPageAction: document.querySelector("#batchPageAction"),
	batchPagesTitle: document.querySelector("#batchPagesTitle"),
	batchPageRange: document.querySelector("#batchPageRange"),
	batchPagePositionRow: document.querySelector("#batchPagePositionRow"),
	batchPagePosition: document.querySelector("#batchPagePosition"),
	batchPageRotateRow: document.querySelector("#batchPageRotateRow"),
	batchPageAngle: document.querySelector("#batchPageAngle"),
	batchPageCropRows: document.querySelector("#batchPageCropRows"),
	batchCropTop: document.querySelector("#batchCropTop"),
	batchCropBottom: document.querySelector("#batchCropBottom"),
	batchCropLeft: document.querySelector("#batchCropLeft"),
	batchCropRight: document.querySelector("#batchCropRight"),
	batchPagesStatus: document.querySelector("#batchPagesStatus"),
	batchPagesCancel: document.querySelector("#batchPagesCancel"),
	batchPagesSubmit: document.querySelector("#batchPagesSubmit"),
	objectStyleButton: document.querySelector("#objectStyleButton"),
	copyStyleButton: document.querySelector("#copyStyleButton"),
	pasteStyleButton: document.querySelector("#pasteStyleButton"),
	exportSelectionButton: document.querySelector("#exportSelectionButton"),
	pasteIntoButton: document.querySelector("#pasteIntoButton"),
	objectBoundsButton: document.querySelector("#objectBoundsButton"),
	objectBoundsPanel: document.querySelector("#objectBoundsPanel"),
	objectBoundsForm: document.querySelector("#objectBoundsForm"),
	objectBoundsCancel: document.querySelector("#objectBoundsCancel"),
	objectBoundsStatus: document.querySelector("#objectBoundsStatus"),
	objectX: document.querySelector("#objectX"),
	objectY: document.querySelector("#objectY"),
	objectWidth: document.querySelector("#objectWidth"),
	objectHeight: document.querySelector("#objectHeight"),
	objectAspect: document.querySelector("#objectAspect"),
	objectAngle: document.querySelector("#objectAngle"),
	objectSkewX: document.querySelector("#objectSkewX"),
	objectSkewY: document.querySelector("#objectSkewY"),
	objectStylePanel: document.querySelector("#objectStylePanel"),
	objectStyleForm: document.querySelector("#objectStyleForm"),
	groupObjectsButton: document.querySelector("#groupObjectsButton"),
	ungroupObjectButton: document.querySelector("#ungroupObjectButton"),
	objectOpacity: document.querySelector("#objectOpacity"),
	objectLinkFields: document.querySelector("#objectLinkFields"),
	objectLinkKind: document.querySelector("#objectLinkKind"),
	objectLinkAddress: document.querySelector("#objectLinkAddress"),
	objectLinkPage: document.querySelector("#objectLinkPage"),
	objectLinkAddressRow: document.querySelector("#objectLinkAddressRow"),
	objectLinkPageRow: document.querySelector("#objectLinkPageRow"),
	objectGradientFields: document.querySelector("#objectGradientFields"),
	gradientTarget: document.querySelector("#gradientTarget"),
	objectBorderFields: document.querySelector("#objectBorderFields"),
	borderEnabled: document.querySelector("#borderEnabled"),
	borderWidth: document.querySelector("#borderWidth"),
	borderColor: document.querySelector("#borderColor"),
	borderColorOriginal: document.querySelector("#borderColorOriginal"),
	borderHorizontal: document.querySelector("#borderHorizontal"),
	borderVertical: document.querySelector("#borderVertical"),
	patternTarget: document.querySelector("#patternTarget"),
	gradientKind: document.querySelector("#gradientKind"),
	gradientControls: document.querySelector("#gradientControls"),
	gradientAngle: document.querySelector("#gradientAngle"),
	gradientStops: document.querySelector("#gradientStops"),
	gradientAdd: document.querySelector("#gradientAdd"),
	objectPatternFields: document.querySelector("#objectPatternFields"),
	patternWidth: document.querySelector("#patternWidth"),
	patternHeight: document.querySelector("#patternHeight"),
	patternXStep: document.querySelector("#patternXStep"),
	patternYStep: document.querySelector("#patternYStep"),
	patternCTM: document.querySelector("#patternCTM"),
	objectStrokeFields: document.querySelector("#objectStrokeFields"),
	objectDash: document.querySelector("#objectDash"),
	objectDashRow: document.querySelector("#objectDashRow"),
	objectDashPattern: document.querySelector("#objectDashPattern"),
	objectDashOffset: document.querySelector("#objectDashOffset"),
	objectCap: document.querySelector("#objectCap"),
	objectJoin: document.querySelector("#objectJoin"),
	objectStyleStatus: document.querySelector("#objectStyleStatus"),
	objectStyleCancel: document.querySelector("#objectStyleCancel"),
	outlinePanel: document.querySelector("#outlinePanel"),
	outlinePanelTitle: document.querySelector("#outlinePanelTitle"),
	outlineForm: document.querySelector("#outlineForm"),
	outlineTitle: document.querySelector("#outlineTitle"),
	outlineParent: document.querySelector("#outlineParent"),
	outlinePosition: document.querySelector("#outlinePosition"),
	outlinePositionRow: document.querySelector("#outlinePositionRow"),
	outlinePage: document.querySelector("#outlinePage"),
	outlineStatus: document.querySelector("#outlineStatus"),
	outlineCancel: document.querySelector("#outlineCancel"),
	outlineSubmit: document.querySelector("#outlineSubmit"),
	pagePanel: document.querySelector("#pagePanel"),
	pageForm: document.querySelector("#pageForm"),
	pagePortrait: document.querySelector("#pagePortrait"),
	pageLandscape: document.querySelector("#pageLandscape"),
	pageWidth: document.querySelector("#pageWidth"),
	pageRangeRow: document.querySelector("#pageRangeRow"),
	pageRange: document.querySelector("#pageRange"),
	pageHeight: document.querySelector("#pageHeight"),
	pageRotateNone: document.querySelector("#pageRotateNone"),
	pageRotateCW: document.querySelector("#pageRotateCW"),
	pageRotateCCW: document.querySelector("#pageRotateCCW"),
	pageRotate180: document.querySelector("#pageRotate180"),
	pageCropFields: document.querySelector("#pageCropFields"),
	pageCropTop: document.querySelector("#pageCropTop"),
	pageCropBottom: document.querySelector("#pageCropBottom"),
	pageCropLeft: document.querySelector("#pageCropLeft"),
	pageCropRight: document.querySelector("#pageCropRight"),
	pageStatus: document.querySelector("#pageStatus"),
	pageCancel: document.querySelector("#pageCancel"),
	saveButton: document.querySelector("#saveButton"),
	saveAsButton: document.querySelector("#saveAsButton"),
	createPanel: document.querySelector("#createPanel"),
	createTitle: document.querySelector("#createTitle"),
	createMode: document.querySelector("#createMode"),
	createImages: document.querySelector("#createImages"),
	createImageQueue: document.querySelector("#createImageQueue"),
	createImageList: document.querySelector("#createImageList"),
	createImageAdd: document.querySelector("#createImageAdd"),
	createImageOrder: document.querySelector("#createImageOrder"),
	createPortrait: document.querySelector("#createPortrait"),
	createLandscape: document.querySelector("#createLandscape"),
	createSize: document.querySelector("#createSize"),
	createMargin: document.querySelector("#createMargin"),
	createPosition: document.querySelector("#createPosition"),
	createSubmit: document.querySelector("#createSubmit"),
	createForm: document.querySelector("#createForm"),
	createName: document.querySelector("#createName"),
	createWidth: document.querySelector("#createWidth"),
	createHeight: document.querySelector("#createHeight"),
	createStatus: document.querySelector("#createStatus"),
	createCancel: document.querySelector("#createCancel"),
	insertPanel: document.querySelector("#insertPanel"),
	insertTitle: document.querySelector("#insertTitle"),
	insertForm: document.querySelector("#insertForm"),
	insertImage: document.querySelector("#insertImage"),
	insertFitRow: document.querySelector("#insertFitRow"),
	insertFit: document.querySelector("#insertFit"),
	insertStatus: document.querySelector("#insertStatus"),
	insertCancel: document.querySelector("#insertCancel"),
	insertSubmit: document.querySelector("#insertSubmit"),
	fontInput: document.querySelector("#fontInput"),
	fontDirectoryInput: document.querySelector("#fontDirectoryInput"),
	togglePagesButton: document.querySelector("#togglePagesButton"),
	toggleMetaButton: document.querySelector("#toggleMetaButton"),
	fontAddButton: document.querySelector("#fontAddButton"),
	fontDirectoryButton: document.querySelector("#fontDirectoryButton"),
	localFontButton: document.querySelector("#localFontButton"),
	prevButton: document.querySelector("#prevButton"),
	nextButton: document.querySelector("#nextButton"),
	pageControl: document.querySelector(".page-control"),
	pageInput: document.querySelector("#pageInput"),
	pageTotal: document.querySelector("#pageTotal"),
	zoomOutButton: document.querySelector("#zoomOutButton"),
	zoomInButton: document.querySelector("#zoomInButton"),
	zoomLabel: document.querySelector("#zoomLabel"),
	fitButton: document.querySelector("#fitButton"),
	fitHeightButton: document.querySelector("#fitHeightButton"),
	rotateButton: document.querySelector("#rotateButton"),
	panButton: document.querySelector("#panButton"),
	continuousButton: document.querySelector("#continuousButton"),
	pageLayoutButton: document.querySelector("#pageLayoutButton"),
	annotationButton: document.querySelector("#annotationButton"),
	imageDPI: document.querySelector("#imageDPI"),
	outputCompression: document.querySelector("#outputCompression"),
	compressionValue: document.querySelector("#compressionValue"),
	dpiValue: document.querySelector("#dpiValue"),
	exportButton: document.querySelector("#exportButton"),
	exportPanel: document.querySelector("#exportPanel"),
	exportForm: document.querySelector("#exportForm"),
	exportFormat: document.querySelector("#exportFormat"),
	exportDPI: document.querySelector("#exportDPI"),
	exportAll: document.querySelector("#exportAll"),
	exportCurrent: document.querySelector("#exportCurrent"),
	exportSpecified: document.querySelector("#exportSpecified"),
	exportRange: document.querySelector("#exportRange"),
	exportRangeStatus: document.querySelector("#exportRangeStatus"),
	exportCancel: document.querySelector("#exportCancel"),
	exportSubmit: document.querySelector("#exportSubmit"),
	emptyState: document.querySelector("#emptyState"),
	progressPanel: document.querySelector("#progressPanel"),
	progressLabel: document.querySelector("#progressLabel"),
	cancelExportButton: document.querySelector("#cancelExportButton"),
	progressBar: document.querySelector("#progressBar"),
	pageFrame: document.querySelector("#pageFrame"),
	viewerPanel: document.querySelector(".viewer-panel"),
	svgHost: document.querySelector("#svgHost"),
	pageListPanel: document.querySelector(".page-list-panel"),
	pageListTitle: document.querySelector("#pageListTitle"),
	navigationTabs: document.querySelector("#navigationTabs"),
	pageSelectionTools: document.querySelector("#pageSelectionTools"),
	pageSelectionCount: document.querySelector("#pageSelectionCount"),
	selectAllPages: document.querySelector("#selectAllPages"),
	finishPageSelection: document.querySelector("#finishPageSelection"),
	navigationContent: document.querySelector("#navigationContent"),
	pagesTab: document.querySelector("#pagesTab"),
	annotationsTab: document.querySelector("#annotationsTab"),
	annotationsPanel: document.querySelector("#annotationsPanel"),
	annotationsFilter: document.querySelector("#annotationsFilter"),
	annotationsKind: document.querySelector("#annotationsKind"),
	annotationsStatus: document.querySelector("#annotationsStatus"),
	annotationsList: document.querySelector("#annotationsList"),
	outlinesTab: document.querySelector("#outlinesTab"),
	pageList: document.querySelector("#pageList"),
	outlineList: document.querySelector("#outlineList"),
	searchTab: document.querySelector("#searchTab"),
	searchPanel: document.querySelector("#searchPanel"),
	searchForm: document.querySelector("#searchForm"),
	searchSubmit: document.querySelector('#searchForm button[type="submit"]'),
	searchInput: document.querySelector("#searchInput"),
	searchCase: document.querySelector("#searchCase"),
	searchWord: document.querySelector("#searchWord"),
	searchRegex: document.querySelector("#searchRegex"),
	searchCrossLine: document.querySelector("#searchCrossLine"),
	searchReplacePanel: document.querySelector("#searchReplacePanel"),
	replaceInput: document.querySelector("#replaceInput"),
	replaceOneButton: document.querySelector("#replaceOneButton"),
	replaceAllButton: document.querySelector("#replaceAllButton"),
	redactSearchButton: document.querySelector("#redactSearchButton"),
	searchStatus: document.querySelector("#searchStatus"),
	searchCount: document.querySelector("#searchCount"),
	searchPrev: document.querySelector("#searchPrev"),
	searchNext: document.querySelector("#searchNext"),
	searchResults: document.querySelector("#searchResults"),
	searchPager: document.querySelector("#searchPager"),
	searchPagePrev: document.querySelector("#searchPagePrev"),
	searchPageNext: document.querySelector("#searchPageNext"),
	searchPageInfo: document.querySelector("#searchPageInfo"),
	metaPanel: document.querySelector(".meta-panel"),
	renderVectorButton: document.querySelector("#renderVectorButton"),
	renderRasterButton: document.querySelector("#renderRasterButton"),
	refreshAppButton: document.querySelector("#refreshAppButton"),
	metaFile: document.querySelector("#metaFile"),
	metaTitle: document.querySelector("#metaTitle"),
	conversionNotice: document.querySelector("#conversionNotice"),
	conversionWarnings: document.querySelector("#conversionWarnings"),
	metaSubject: document.querySelector("#metaSubject"),
	metaAuthor: document.querySelector("#metaAuthor"),
	metaCreationDate: document.querySelector("#metaCreationDate"),
	metaModDate: document.querySelector("#metaModDate"),
	metaCreator: document.querySelector("#metaCreator"),
	metaType: document.querySelector("#metaType"),
	metaVersion: document.querySelector("#metaVersion"),
	metaSignatures: document.querySelector("#metaSignatures"),
	metaFonts: document.querySelector("#metaFonts"),
	attachmentDialog: document.querySelector("#attachmentDialog"),
	attachmentForm: document.querySelector("#attachmentForm"),
	attachmentTitle: document.querySelector("#attachmentTitle"),
	attachmentFile: document.querySelector("#attachmentFile"),
	attachmentFileRow: document.querySelector("#attachmentFileRow"),
	attachmentName: document.querySelector("#attachmentName"),
	attachmentNameRow: document.querySelector("#attachmentNameRow"),
	attachmentStatus: document.querySelector("#attachmentStatus"),
	attachmentCancel: document.querySelector("#attachmentCancel"),
	attachmentSubmit: document.querySelector("#attachmentSubmit"),
	signaturePanel: document.querySelector("#signaturePanel"),
	structurePanel: document.querySelector("#structurePanel"),
	structureList: document.querySelector("#structureList"),
	structureSummary: document.querySelector("#structureSummary"),
	structureManage: document.querySelector("#structureManage"),
	structureDialog: document.querySelector("#structureDialog"),
	structureForm: document.querySelector("#structureForm"),
	structureEntry: document.querySelector("#structureEntry"),
	structureNodeSelect: document.querySelector("#structureNodeSelect"),
	structureAction: document.querySelector("#structureAction"),
	structureFields: document.querySelector("#structureFields"),
	structureType: document.querySelector("#structureType"),
	structureName: document.querySelector("#structureName"),
	structureNamespace: document.querySelector("#structureNamespace"),
	structureText: document.querySelector("#structureText"),
	structureAttributes: document.querySelector("#structureAttributes"),
	structureBinding: document.querySelector("#structureBinding"),
	structureReferences: document.querySelector("#structureReferences"),
	structureSource: document.querySelector("#structureSource"),
	structureXMLTypeRow: document.querySelector("#structureXMLTypeRow"),
	structureXMLType: document.querySelector("#structureXMLType"),
	structureXMLNamespaceRow: document.querySelector("#structureXMLNamespaceRow"),
	structureXMLNamespace: document.querySelector("#structureXMLNamespace"),
	structureXMLFile: document.querySelector("#structureXMLFile"),
	structureXML: document.querySelector("#structureXML"),
	structureStatus: document.querySelector("#structureStatus"),
	structureSubmit: document.querySelector("#structureSubmit"),
	signatureSummary: document.querySelector("#signatureSummary"),
	signatureClear: document.querySelector("#signatureClear"),
	signatureList: document.querySelector("#signatureList"),
	annotationNote: document.querySelector("#annotationNote"),
	annotationNoteTitle: document.querySelector("#annotationNoteTitle"),
	annotationTool: document.querySelector("#annotationTool"),
	penButton: document.querySelector("#penButton"),
	penTool: document.querySelector("#penTool"),
	annotationCreate: document.querySelector("#annotationCreate"),
	annotationCreateTitle: document.querySelector("#annotationCreateTitle"),
	annotationCreateStatus: document.querySelector("#annotationCreateStatus"),
	objectPicker: document.querySelector("#objectPicker"),
	objectPickerTitle: document.querySelector("#objectPickerTitle"),
	objectPickerList: document.querySelector("#objectPickerList"),
	annotationForm: document.querySelector("#annotationForm"),
	annotationFields: document.querySelector("#annotationFields"),
	annotationRemark: document.querySelector("#annotationRemark"),
	annotationCreator: document.querySelector("#annotationCreator"),
	annotationStatus: document.querySelector("#annotationStatus"),
	annotationClose: document.querySelector("#annotationClose"),
	annotationSubmit: document.querySelector("#annotationSubmit"),
	annotationDetail: document.querySelector("#annotationDetail"),
	redactPanel: document.querySelector("#redactPanel"),
	redactForm: document.querySelector("#redactForm"),
	redactFillColor: document.querySelector("#redactFillColor"),
	redactOverlayColor: document.querySelector("#redactOverlayColor"),
	redactOverlayText: document.querySelector("#redactOverlayText"),
	redactCleanRemarks: document.querySelector("#redactCleanRemarks"),
	redactStatus: document.querySelector("#redactStatus"),
	redactCancel: document.querySelector("#redactCancel"),
	redactSubmit: document.querySelector("#redactSubmit"),
	stampLibraryPanel: document.querySelector("#stampLibraryPanel"),
	stampLibraryForm: document.querySelector("#stampLibraryForm"),
	stampTabGenerator: document.querySelector("#stampTabGenerator"),
	stampTabSignature: document.querySelector("#stampTabSignature"),
	stampGeneratorView: document.querySelector("#stampGeneratorView"),
	stampSignatureView: document.querySelector("#stampSignatureView"),
	stampGeneratorActions: document.querySelector("#stampGeneratorActions"),
	stampSignatureActions: document.querySelector("#stampSignatureActions"),
	sealPreviewImage: document.querySelector("#sealPreviewImage"),
	sealPreviewPlaceholder: document.querySelector("#sealPreviewPlaceholder"),
	sealStyle: document.querySelector("#sealStyle"),
	sealColor: document.querySelector("#sealColor"),
	sealTitle: document.querySelector("#sealTitle"),
	sealSubTitle: document.querySelector("#sealSubTitle"),
	sealCode: document.querySelector("#sealCode"),
	sealWidthMM: document.querySelector("#sealWidthMM"),
	sealNormal: document.querySelector("#sealNormal"),
	sealInverted: document.querySelector("#sealInverted"),
	sealDownloadButton: document.querySelector("#sealDownloadButton"),
	signaturePad: document.querySelector("#signaturePad"),
	signatureColor: document.querySelector("#signatureColor"),
	signatureWidth: document.querySelector("#signatureWidth"),
	signaturePhotoFile: document.querySelector("#signaturePhotoFile"),
	signatureClearButton: document.querySelector("#signatureClearButton"),
	signaturePhotoButton: document.querySelector("#signaturePhotoButton"),
	signatureDownloadButton: document.querySelector("#signatureDownloadButton"),
	stampLibraryStatus: document.querySelector("#stampLibraryStatus"),
	stampLibraryClose: document.querySelector("#stampLibraryClose"),
	stampInsertButton: document.querySelector("#stampInsertButton"),
	docFontList: document.querySelector("#docFontList"),
	docFontSummary: document.querySelector("#docFontSummary"),
	embedAllFontsButton: document.querySelector("#embedAllFontsButton"),
	externalizeAllFontsButton: document.querySelector("#externalizeAllFontsButton"),
	availableFontSummary: document.querySelector("#availableFontSummary"),
	fontPermissionHint: document.querySelector("#fontPermissionHint"),
	fontList: document.querySelector("#fontList"),
	statusText: document.querySelector("#statusText"),
};

const fontManager = new FontManager({
	host: nativeHost,
	onChange: scheduleFontSync,
	onPermissionChange: updateFontPermissionHint,
});
const fontPicker = new FontPicker(el.textFont, el.textFontToggle, el.textFontList, changeTextFont, () => {
	sizePicker.close();
	selectPicker.close();
	tableController.closeGridPopover();
	const owner = documentTab();
	if (owner.state.editing && !owner.state.textFontInitialized) {
		void initializeTextFont(owner).catch(() => {});
	}
	loadEditorFonts();
}, groupTextFonts);
const sizePicker = new SizePicker(el.textSize, el.textSizeToggle, el.textSizeList, () => changeTextStyle(false), () => { fontPicker.close(); selectPicker.close(); tableController.closeGridPopover(); });
const selectPicker = new SelectPicker(
	() => { fontPicker.prepareCommit(); sizePicker.prepareCommit(); tableController.closeGridPopover(); },
	select => !isTextControlNode(select) && hasPendingCanvasEdit() ? commitPendingEdit(documentTab()) : true,
);
const textFormatButtons = [...document.querySelectorAll("[data-text-format]")];
const textAlignButtons = [...document.querySelectorAll("[data-text-align]")];
const textBackground = document.querySelector("#textBackground");
let shapeToolMode = "rectangle", arrowToolMode = "arrow", penToolMode = "pen-round", textColorChoice = "#000000", textBackgroundChoice = "#facc15", shapeFillColorChoice = "#dcefeb", shapeStrokeColorChoice = "#000000", shapeFillDefault = false, shapeStrokeDefault = true, shapeWidthDefault = "1";
const editorInputs = new Map();
const annotationFields = Object.fromEntries(["CreateForm", "CreateCancel", "Content", "Old", "Font", "Text", "TextRow", "Color", "Image", "ImageRow", "Author", "LinkKind", "Address", "AddressRow", "Target", "TargetRow", "X", "Y", "Width", "Height", "Angle", "Opacity", "Tile", "Gap", "GapRow", "Placement", "PlacementLabel", "Pick", "Scope", "Pages"].map(key => [key, document.querySelector(`#annotation${key}`)]));
const annotationList = new VirtualList(el.annotationsList, createAnnotationRow);
const outlineVirtualHost = document.createElement("div");
outlineVirtualHost.className = "outline-virtual";
const outlineList = new VirtualList(outlineVirtualHost, createOutlineRow);
outlineList.rowHeight = 32;
outlineVirtualHost.addEventListener("click", handleOutlineClick);
outlineVirtualHost.addEventListener("keydown", handleOutlineKeyDown);

const canvasEditor = new CanvasEditor(el.viewerPanel, {
	textControls: [el.appearanceButton, el.appearancePanel, ...textAlignButtons, el.textFont, el.textFontToggle, el.textFontList, el.textSize, el.textSizeToggle, el.textSizeList, el.textColorButton, el.textColor, el.textLineHeight, el.textSpacing, el.textWrap, el.paragraphButton, el.paragraphPanel, textBackground, ...textFormatButtons, el.undoButton, el.redoButton, el.saveButton, el.saveAsButton, el.fontInput, el.textReflow],
	keepTextFocus: () => el.appearancePanel.open || fontPicker.open || sizePicker.open || el.confirmPanel.open || el.closePanel.open || el.paragraphPanel.open || canvasEditor.input?.fontDialog,
	prepareTextCommit: () => flushEditorInputs(null, true),
	onTextFormat: changeRangeFormat,
	onRichInput: ensureRichInput,
	textClipboardScope: () => `${documentTab().id}:${documentContentKey(state)}:${state.editorInfo?.revision ?? ""}`,
	getTextClipboard: () => workspace.textClipboard,
	setTextClipboard: clipboard => { workspace.textClipboard = clipboard; },
	scrollBy: (x, y) => { el.viewerPanel.scrollLeft += x; pageView.scrollViewerBy(y); },
	busy: () => document.body.hasAttribute("data-busy") || Boolean(documentTab().lightEditTask),
	heavyBusy: () => document.body.hasAttribute("data-busy"),
	rotation: () => state.rotation,
	canInsert: (index) => pageCan("insert", index),
	onPage: (index) => {
		if (index !== state.pageIndex) pageView.setCurrentPage(index);
	},
	onHover: (item) => {
		scheduleHoverObjectDetail(item);
	},
	onSelect: (item, previous, restoring) => {
		if (!restoring && item && item.index !== state.pageIndex) pageView.setCurrentPage(item.index);
		if (state.editing && item?.surface) pageView.syncSurfaceOverlayScale(item.surface);
		if (state.editing && item) {
			const members = item.items || [item];
			if (members.some(member => member?.lite)) {
				void ensureObjectDetails(documentTab(), item.index, members, { priority: 0 });
			}
		}
		updateObjectControls(item);
		const reason = objectEditReason(item), previousReason = objectEditReason(previous);
		if (state.editing && state.doc && !document.body.hasAttribute("data-busy")
			&& (reason || previousReason && el.statusText.textContent === previousReason)) {
			setStatus(reason || pageStatus(state.pageIndex, state.doc.pageCount));
		}
	},
	onTransform: (item, change) => changeDocument(item.items ? "ofdgoTransformObjects" : "ofdgoTransformObject", item,
		change.x + item.x * (1 - change.scale), change.y + item.y * (1 - change.scale), change.scale),
	onRotate: (item, degrees) => changeDocument("ofdgoRotateObjects", { ...item, id: (item.items || [item]).map(member => member.id) }, degrees),
	onNudgeChange: () => {
		updatePendingChanges();
		el.undoButton.disabled = !state.ready || state.exporting || !state.editorInfo?.canUndo && !canvasEditor.nudgeChanged();
	},
	onReshape: (item, box) => changeDocument("ofdgoReshapeObject", item, box.x, box.y, box.width, box.height, Boolean(item.oriented)),
	onResize: (item, box) => item.type === "TableObject"
		? tableController.runAction(item, "resizeTable", { x: box.x, y: box.y, width: box.width, height: box.height })
		: changeDocument("ofdgoResizeObjects", { ...item, id: [item.id] }, box.x, box.y, box.width, box.height),
	isTableCellMode: item => tableController.isCellMode(item),
	onTablePointerDown: (item, event) => tableController.handlePointerDown(item, event),
	onTableSelectPoint: (item, point) => tableController.selectCellAtPoint(item, point),
	onTableKeyDown: event => tableController.handleKeyDown(event),
	onTextTab: (editing, shift) => tableController.handleTextTab(editing, shift),
	onTextWidth: (item, box) => item.richText
		? saveRichText(item, { ...item.richText, layout: { ...item.richText.layout, wrap: true } }, [], { ...item, frameWidth: box.width, frameOffset: box.x - item.x })
		: changeDocument("ofdgoLayoutText", item, box.x - item.x, box.width, true, item.align || "", item.paragraphHeight || 0, item.letterSpacing || 0, ...textIndents(item)),
	onCrop: (item, box) => changeDocument("ofdgoCropImage", item, box.x, box.y, box.width, box.height),
	onCropChange: () => {
		if (canvasEditor.crop?.item?.surface) pageView.syncSurfaceOverlayScale(canvasEditor.crop.item.surface);
		updatePendingChanges();
		updateObjectControls(canvasEditor.selected);
		syncSelection();
		if (state.fontRenderPending) window.setTimeout(refreshPendingFonts, 0);
	},
	onDelete: (item) => changeDocument(item.items ? "ofdgoDeleteObjects" : "ofdgoDeleteObject", item),
	onErase: (items, box, points) => {
		const blocked = items.find(item => !canEditObject(item, box ? "arrange" : "delete"));
		if (blocked) { setStatus(objectEditReason(blocked) || "对象暂不可擦除"); return false; }
		const item = { index: items[0].index, id: items.map(item => item.id), items };
		if (points) return changeDocument("ofdgoEraseObjectsPath", item, points);
		return box ? changeDocument("ofdgoEraseObjects", item, box.x, box.y, box.width, box.height)
			: changeDocument("ofdgoDeleteObjects", item);
	},
	onRedact: (pageIndex, box) => {
		openRedactPanel("region", { page: pageIndex, box: { x: box.x, y: box.y, w: box.width, h: box.height } });
	},
	onEdit: editCanvasObject,
	onPick: openObjectPicker,
	drawStyle: shapeStyle,
	onTool: () => {
		updateDrawingControls();
		const ownerTab = documentTab(), ownerState = ownerTab.state, entry = ownerState.annotationCreate;
		if (entry?.picking && !entry.suspended && canvasEditor.tool !== "annotation:watermark") {
			queueMicrotask(() => {
				if (ownerState.annotationCreate === entry && entry.picking && !entry.suspended && isForegroundDocument(ownerTab)) {
					entry.picking = false;
					if (!ownerState.editing || entry.openSeq !== ownerState.openSeq || canvasEditor.tool) {
						ownerState.annotationCreate = null;
						return;
					}
					el.annotationCreate.showModal();
				}
			});
		}
	},
	onDraw: (index, shape, box, style) => changeDocument("ofdgoInsertShape", null, index, shape,
		box.x, box.y, box.width, box.height, style.fill, style.fillColor, style.stroke, style.strokeColor, style.lineWidth),
	onDrawText: beginCanvasText,
	onDrawAnnotation: placeAnnotation,
	onDrawInk: (index, points, style, pressure) => changeDocument("ofdgoInsertInk", null, index, JSON.stringify(points), style.lineWidth, pressure, style.strokeColor),
	onInkError: error => showError(error, false),
	onPreviewText: previewCanvasText,
	onCommitRichText: saveRichText,
	onPreviewRichText: validateRichText,
	onTextError: (message, previous) => {
		if (message) setStatus(message);
		else if (el.statusText.textContent === previous) setStatus(state.doc ? pageStatus(state.pageIndex, state.doc.pageCount) : STATUS.ready);
	},
	onCommitText: commitCanvasText,
	onTextChange: () => {
		const editing = canvasEditor.input;
		updatePendingChanges();
		if (editing?.rich || editing?.source) {
			scheduleObjectControlsUpdate();
		}
		if (!editing) {
			cancelScheduledObjectControlsUpdate();
			updateObjectControls(canvasEditor.selected);
			updateTextFonts(canvasEditor.selected, true);
			syncSelection();
			if (state.fontRenderPending) window.setTimeout(refreshPendingFonts, 0);
		}
	},
});
const focusCanvasViewer = canvasEditor.focus.bind(canvasEditor);
canvasEditor.focus = () => { if (!formDialogOpen()) focusCanvasViewer(); };

const pageView = createPageView({
	get state() { return state; },
	get wasmWorker() { return wasmWorker; },
	get activeTab() { return workspace.active; },
	get tabs() { return workspace.tabs; },
	callPageText, callRenderPage, callWASM, cancelOperation, canvasEditor, clearRegionHighlights, clearSurfaceOverlays, commitPendingEdit, documentTab, el,
	enablePageDrag, formatSize, hasPendingCanvasEdit, isDocumentSelection, isForegroundDocument, mountAnnotationNotes,
	mountEditorObjects, mountPageLinks, loadPageObjects, onViewerScrollSettled: () => wakeCompleteSource(documentTab()), onRotate: () => tableController.syncOverlay(tableController.activeItem()), pageCan, pageIndexByID, pageStatus,
	releaseMediaPlayers, renderSearchHighlights, loadEditorMembers, scheduleOpenActions, selectThumbnailPage,
	setBusy, setPageOpenAction, setProgress, setStatus, showError, syncPageID, syncPageSelection, syncThumbnailTabIndex,
	updateControls, updateEditorTools, updatePageNavigationControls, updateZoomControls, wasmRequests,
});

let resourceManager = createResourceManager();
let settings = createSettings();
let invoicePanel = createInvoicePanel();
let state = createDocumentState();

async function resolveTableInsertFont(tab) {
	const target = tab.state;
	let font = target.textDefaults.fontChoice || target.textFonts[Number(fontPicker.value)];
	if (!font || font.disabled) {
		const embedded = target.doc?.fonts?.find(item => item.embedded);
		if (embedded) return { id: embedded.id, data: null };
		font = fontManager.editorFonts().find(item => !item.disabled);
	}
	if (!font || font.disabled) {
		setStatus("尚未添加字体");
		if (!el.tablePanel.open) el.textFont.focus();
		return null;
	}
	const key = font.embedded ? font.id.slice(9) : "";
	if (key && target.doc?.fonts?.some(item => item.id === key && item.embedded)) {
		return { id: key, data: null };
	}
	const data = await readTextFont(font, tab);
	return { id: "", data };
}

async function loadCellRichFonts(item, model, tab = documentTab()) {
	const wasmSeq = tab.state.wasmSeq;
	const callWASM = (name, ...args) => {
		if (tab.closed || wasmSeq !== tab.state.wasmSeq) throw new Error("文档已更改");
		return callTabWASM(tab, name, ...args);
	};
	const nonEmpty = model.runs.some(run => run.text);
	const fontData = nonEmpty ? await callWASM("ofdgoRichTextFonts", JSON.stringify(model)) : [];
	const resources = new Map(fontData.map(font => [font.key, font.data]));
	const faces = new Map(), pending = [...new Set(model.runs.map(run => run.format.font).filter(Boolean))];
	await Promise.all(Array.from({ length: Math.min(4, pending.length) }, async () => {
		while (pending.length) {
			const id = pending.shift();
			let data = resources.get(id);
			if (!data) {
				const loaded = await callWASM("ofdgoEditorFont", id, false, item.index, item.id);
				data = loaded?.bytes;
				if (data) resources.set(id, data);
			}
			if (!data) throw new Error("字体不可用");
			const face = await new FontFace(`ofdgo-table-${randomID()}`, data, fontFaceStyle(data)).load();
			if (tab.closed || wasmSeq !== tab.state.wasmSeq) throw new Error("文档已更改");
			faces.set(id, face);
		}
	}));
	const firstID = model.runs[0]?.format?.font;
	return { firstFace: faces.get(firstID) || faces.values().next().value, faces, resources };
}

const tableController = createTableController({
	el,
	getState: () => state,
	getCanvasEditor: () => canvasEditor,
	getDocumentTab: documentTab,
	isForegroundDocument,
	changeDocument,
	waitLightEdit,
	commitPendingEdit,
	hasPendingCanvasEdit,
	pageCan,
	visiblePageBounds,
	updateObjectControls,
	syncColorIndicator,
	displayPoints,
	pointsMillimeters,
	inputMillimeters,
	requestLocalFontsBeforeOpen,
	resolveTableInsertFont,
	loadCellRichFonts,
	setBusy,
	showError,
	getDocumentDialogs: () => documentDialogs,
	formDialogOpen,
	closePopovers: () => { fontPicker.close(); sizePicker.close(); selectPicker.close(); },
});
let remoteDownload = null;
let wasmWorker = null;
let wasmRequestID = 0;
let wasmRecoveryTimer = 0;
let credentialRequest = null;
let documentDialogs = null;
let confirmationTask = Promise.resolve();
let cancelPageTouch = null;
let createImagePicker = null;
let aboutBackdrop = false;
let sealPreview = null;
let structureXMLSequence = 0;

function createResourceManager() {
	return { kind: "Font", scope: "", viewScope: "", views: new Map(), items: [], filteredItems: [], start: -1, end: -1, selected: null, references: [], referenceOffset: 0, targets: [], pick: null, busy: false, sequence: 0, url: null, fileAction: null };
}

function createSettings() {
	return { kind: "bookmarks", locked: false, views: new Map(), sequence: 0, busy: false, page: 0, scope: "document", panelScope: "", object: "", path: [], selected: -1, data: null, actions: [], drafts: new Map(), view: "", baseline: {}, suspended: false, invoice: false };
}

function createInvoicePanel() {
	return { tab: "basic", views: new Map(), entries: [], formats: [], drafts: new Map(), key: "", result: null };
}

function createDocumentState() {
	return {
		conversionWarnings: [],
		annotationEdit: null,
		annotationCreate: null,
		ready: false,
		wasmExited: false,
		wasmSeq: 0,
		wasmRecovering: false,
		wasmRecoveries: 0,
		exporting: false,
		saving: false,
		saveRequestID: 0,
		signing: false,
		signCanceled: false,
		exportRequestID: 0,
		editing: false,
		selectObjects: true,
		dirty: false,
		editorInfo: null,
		editorViews: new Map(),
		recoveredFonts: new Map(),
		recoveringFonts: new Map(),
		signatureDetails: new Set(),
		savedRevision: null,
		saveHandle: null,
		saveStamp: null,
		encryptionDirty: false,
		fontDirty: false,
		savedEncrypted: false,
		editorSyncPending: false,
		insertObject: null,
		importPageCount: 0,
		importDocumentCount: 0,
		importDocumentMode: false,
		importEncrypted: false,
		importing: false,
		importSeq: 0,
		imageImporting: false,
		createInsert: false,
		createPackage: false,
		createDocumentAt: null,
		createImageQueue: null,
		documentManagement: null,
		versionManagement: null,
		infoDocumentIndex: null,
		pageSelection: new Set(),
		pageSelectionAnchor: null,
		pageMultiSelect: false,
		pageTouchPointer: null,
		outlineSelection: null,
		outlineSeq: 0,
		openActionEnabled: false,
		openActionDocument: false,
		openActionPage: null,
		openActionTask: null,
		openActionPending: null,
		openActionFrame: 0,
		outlineAction: "add",
		styleOriginal: null,
		boundsTarget: null,
		styleTarget: null,
		paragraphTarget: null,
		objectClipboardToken: null,
		styleClipboard: null,
		objectDistribution: null,
		outlineExpanded: new Map(),
		textFonts: [],
		textFontID: null,
		textFontInitialized: false,
		textFontInitializing: null,
		textDefaults: { type: "TextObject", size: 16 * 25.4 / 72, color: "#000000", wrap: true, align: "left", paragraphHeight: 0, letterSpacing: 0 },
		ofdBytes: null,
		sourceFile: null,
		sourceHandle: null,
		sourceFormat: "",
		sourceComplete: false,
		fileName: "ofdgo.ofd",
		openSeq: 0,
		sessionSeq: 0,
		pageSeq: 0,
		searchSeq: 0,
		searchQuery: "",
		searchOptions: { caseSensitive: false, wholeWord: false, regex: false, crossLine: false },
		searchOptionKey: "",
		searchMatches: [],
		searchMatchMap: new Map(),
		searchIndex: -1,
		searchResultPage: 0,
		searchRunning: false,
		searchController: null,
		searchStartPage: 0,
		searchScanned: 0,
		searchCompleted: false,
		searchPaused: false,
		searchTruncated: false,
		imagePastePage: "",
		imagePasteStep: 0,
		outlinesDirty: false,
		outlineView: null,
		importFile: null,
		exportCancel: null,
		navigationScroll: new Map(),
		annotationFilter: {scope: null, query: "", kind: ""},
		fontSyncPending: false,
		fontCatalogLoading: false,
		fontFacesLoading: false,
		fontRenderPending: false,
		fontSyncing: false,
		doc: null,
		pageIndex: 0,
		pageNavigation: null,
		scale: 1,
		rotation: 0,
		panMode: false,
		pan: null,
		fitMode: "width",
		continuous: false,
		pageLayoutPreference: 1,
		get pageLayout() {
			return this.doc?.pageCount > 1 ? this.pageLayoutPreference : 1;
		},
		renderAnnotations: true,
		renderBackend: "default",
		renderMode: "svg",
		renderDPI: DEFAULT_IMAGE_DPI,
		...createCacheMaps(),
		detachedPages: new Map(),
		mediaPlayers: new Map(),
		svgFontLoads: new Map(),
		selectedPages: new Set(),
		documentSelection: null,
		pageInFlight: new Map(),
		pageLoadSeq: 0,
		pageRenderQueue: [],
		pagePrefetchIndex: null,
		pagePrefetchDirection: 1,
		pageRenderRunning: false,
		pageRenderWorkers: 0,
		pagePresentQueue: new Map(),
		pagePresentFrame: 0,
		pageObserver: null,
		visiblePages: new Set(),
		scrollFrame: 0,
		viewerFastScroll: false,
		viewerScrollTimer: 0,
		viewerLastScrollTop: 0,
		viewerLastScrollTime: 0,
		pageWindow: null,
		thumbnailWindow: null,
		thumbnailFrame: 0,
		thumbFastScroll: false,
		thumbScrollTimer: 0,
		thumbLastScrollTop: 0,
		thumbLastScrollTime: 0,
		revealThumbTimer: 0,
		pageDragIndex: null,
		pageListCurrent: null,
		pageListPair: -1,
		thumbnailObserver: null,
		visibleThumbnails: new Set(),
		exportFormats: [],
		exportPages: null,
		exportBackdrop: false,
		encryptionChanged: false,
		showPages: !COMPACT_LAYOUT.matches,
		showMeta: !COMPACT_LAYOUT.matches,
	};
}

function activeNativeIDs(skipTab = null) {
	const ids = new Set();
	const collect = value => {
		if (!value || typeof value !== "object") return;
		if (value.nativeFile) ids.add(value.nativeFile);
		if (value.nativeHandle) ids.add(value.nativeHandle);
		if (value.handle?.nativeHandle) ids.add(value.handle.nativeHandle);
	};
	for (const tab of workspace.tabs) {
		if (tab === skipTab || tab.closed) continue;
		collect(tab.state.ofdBytes);
		collect(tab.state.saveHandle);
		collect(tab.state.importFile);
		for (const file of tab.opening?.files || []) collect(file);
		for (const entry of tab.state.createImageQueue?.entries || []) collect(entry.file);
	}
	for (const [tab, dialogState] of documentDialogs?.tabs || []) {
		if (tab === skipTab || tab.closed) continue;
		if (tab === documentDialogs.owner) {
			for (const panel of dialogState.stack || []) {
				for (const input of panel.querySelectorAll('input[type="file"]')) {
					for (const file of input.files || []) collect(file);
				}
			}
			continue;
		}
		for (const entry of dialogState.entries?.values() || []) {
			for (const item of entry.snapshot?.nodes || []) {
				for (const file of item.files || []) collect(file);
			}
		}
	}
	for (const item of batch.items) collect(item.file);
	return ids;
}

function releaseNative(value, skipTab = null) {
	if (!nativeHost || !value) return Promise.resolve();
	return nativeHost.release(value, { exclude: activeNativeIDs(skipTab) });
}

function releaseFormFiles(form) {
	if (!nativeHost || !form) return Promise.resolve();
	const files = [];
	for (const input of form.querySelectorAll('input[type="file"]')) {
		if (input.files?.length) files.push(...input.files);
		delete input.files;
		input.value = "";
	}
	return releaseNative(files);
}

function createPrintDialog(tab) {
	const panel = el.printPanel.cloneNode(true);
	el.printPanel.remove();
	documentDialogs.register(panel, {shared:false});
	return new PrintDialog({
		panel,
		nativeHost,
		show: panel => documentDialogs.openFor(tab, panel),
		savePicker: options => nativeHost || window.showSaveFilePicker ? saveFilePicker(options) : null,
		release: value => releaseNative(value),
		download: (bytes, mime, name) => nativeHost ? nativeHost.download(bytes, mime, name) : downloadBytes(bytes, mime, name),
		cancel: tab => {
			for (const [id, request] of wasmRequests) if (request.tab === tab && ["ofdgoPreparePrint", "ofdgoLayoutPrint", "ofdgoPrintSide", "ofdgoPrintPDF"].includes(request.name)) cancelOperation(id);
		},
	});
}

function isTextControlNode(node) {
	if (!node) return false;
	const editing = canvasEditor.input?.input;
	if (editing && (node === editing || editing.contains(node))) return true;
	return Boolean(canvasEditor.options.textControls?.some(control => control === node || control?.contains?.(node)));
}

function hasPendingCanvasEdit(tab = documentTab(), keepText = false) {
	if (typeof tab === "boolean") {
		keepText = tab;
		tab = documentTab();
	}
	if (!tab) return false;
	const lightPending = Boolean(tab.lightEditTask || tab.lightEditPromise || tab.lightEditQueue);
	if (tab !== workspace.active) return lightPending;
	return Boolean(lightPending || canvasEditor.inkFlushing || canvasEditor.inkFlushPromise || canvasEditor.inkQueue?.length || canvasEditor.nudge || canvasEditor.nudgeCommit || !keepText && canvasEditor.input || canvasEditor.crop || canvasEditor.cropCommit);
}

function isDocumentBusy(tab = documentTab()) {
	return document.body.hasAttribute("data-busy") || Boolean(tab?.lightEditTask);
}

async function waitLightEdit(tab = documentTab()) {
	while (tab?.lightEditPromise || tab?.lightEditQueue) {
		if (tab.lightEditQueue) await tab.lightEditQueue.catch(() => {});
		if (tab.lightEditPromise) await tab.lightEditPromise.catch(() => {});
	}
}

async function commitPendingEdit(tab = documentTab(), options = {}) {
	const { keepText = false, requireEditing = false, allowBusy = false } = options;
	const target = tab?.state;
	if (!target) return false;
	await waitLightEdit(tab);
	const content = documentContentKey(target), sessionSeq = target.sessionSeq;
	const active = () => isForegroundDocument(tab)
		&& content === documentContentKey(tab.state)
		&& sessionSeq === tab.state.sessionSeq
		&& (!requireEditing || tab.state.editing)
		&& (allowBusy || !document.body.hasAttribute("data-busy"));
	if (!active()) return false;
	const flushed = flushEditorInputs();
	if (flushed && (await flushed === false || !active())) return false;
	if (!await canvasEditor.flushInk() || !active()) return false;
	if ((canvasEditor.nudge || canvasEditor.nudgeCommit) && (!await canvasEditor.commitNudge() || !active())) return false;
	if (!keepText && canvasEditor.input && (!await canvasEditor.commitText() || !active())) return false;
	if ((canvasEditor.crop || canvasEditor.cropCommit) && (!await canvasEditor.commitCrop() || !active())) return false;
	await waitLightEdit(tab);
	return active();
}

function preventPendingEditBlur(event) {
	if (event.button !== 0 || !(canvasEditor.input || canvasEditor.nudge)) return;
	const target = event.target instanceof Element ? event.target : event.target?.parentElement;
	if (!target || isTextControlNode(target)) return;
	const label = target.closest("label");
	if (target.closest("input, textarea, select, [contenteditable]") || label?.control && label.control.matches("input, textarea, select")) return;
	const interactive = target.closest("button, summary, .document-tab");
	if (interactive && !interactive.matches(":disabled")) event.preventDefault();
}

for (const region of [el.documentTabs, el.documentNewTab, document.querySelector(".toolbar"), el.pageListPanel, el.metaPanel]) {
	region?.addEventListener("pointerdown", preventPendingEditBlur);
}

async function openPrintPanel() {
	const tab = documentTab();
	if (!tab.state.doc || !tab.state.ready || document.body.hasAttribute("data-busy") || formDialogOpen()) return;
	const flushed = flushEditorInputs();
	if (flushed && await flushed === false) return;
	if (hasPendingCanvasEdit() && !await commitPendingEdit(tab)) return;
	if (!isForegroundDocument(tab) || !tab.state.doc || !tab.state.ready || document.body.hasAttribute("data-busy") || formDialogOpen()) return;
	tab.print ||= createPrintDialog(tab);
	tab.print.open({tab, document:documentEntryKey(tab.state.doc.documents?.[tab.state.doc.documentIndex || 0]), call:(name, ...args) => callTabWASM(tab, name, ...args), page:tab.state.pageIndex,
		selection:tab.state.pageSelection.size ? selectedPageIndexes() : [], annotations:tab.state.renderAnnotations,
		permissions:tab.state.doc.permissions,
		name:tab.state.fileName || tab.state.doc.title || "OFDGo"});
}

el.printButton.addEventListener("click", openPrintPanel);
el.editorTools.addEventListener("scroll", () => { fontPicker.position(); sizePicker.position(); });

function updatePendingChanges() {
	setDirty(state.encryptionDirty || state.fontDirty || Boolean(state.editorInfo) && (state.editorInfo.revision !== state.savedRevision
		|| canvasEditor.textChanged() || canvasEditor.cropChanged() || canvasEditor.nudgeChanged()));
}

el.documentSelect.addEventListener("change", () => switchDocument(Number(el.documentSelect.value)));

el.editorTools.addEventListener("pointerdown", (event) => {
	if (event.button !== 0 || !(canvasEditor.input || canvasEditor.nudge)) return;
	const target = event.target instanceof Element ? event.target : event.target?.parentElement;
	if (!target) return;
	const label = target.closest("label");
	if (target.closest("input, textarea, select, [contenteditable]") || label?.control && label.control.matches("input, textarea, select")) return;
	event.preventDefault();
});

function editorClick(button, action, keepText = false, requireEditing = true) {
	button.addEventListener("click", async () => {
		const owner = documentTab(), content = documentContentKey(state);
		const active = () => isForegroundDocument(owner) && content === documentContentKey(state) && (!requireEditing || owner.state.editing) && !document.body.hasAttribute("data-busy");
		if (!active()) return;
		if (owner.state.editing) {
			await waitLightEdit(owner);
			if (!active()) return;
			const flushed = flushEditorInputs();
			if (flushed && (await flushed === false || !active())) return;
			if (!await canvasEditor.flushInk() || !active()) return;
			if ((canvasEditor.nudge || canvasEditor.nudgeCommit) && (!await canvasEditor.commitNudge() || !active())) return;
			if (!keepText && canvasEditor.input && (!await canvasEditor.commitText() || !active())) return;
			if ((canvasEditor.crop || canvasEditor.cropCommit) && (!await canvasEditor.commitCrop() || !active())) return;
			await waitLightEdit(owner);
			if (!active()) return;
		}
		return action();
	});
}

function editorSelect(select, action) {
	select.addEventListener("change", async () => {
		const value = select.value;
		select.value = "";
		if (!value) return;
		const tab = documentTab();
		if (hasPendingCanvasEdit() && !await commitPendingEdit(tab, { requireEditing: true })) return;
		if (!isForegroundDocument(tab) || !tab.state.editing || document.body.hasAttribute("data-busy")) return;
		return action(value, tab);
	});
}

editorClick(el.selectObjectButton, () => {
	if (document.body.hasAttribute("data-busy")) {
		return;
	}
	state.selectObjects = !state.selectObjects || state.panMode || Boolean(canvasEditor.tool);
	canvasEditor.setTool("");
	if (state.selectObjects && state.panMode) {
		pageView.togglePan();
	}
	updateEditorTools();
});
editorClick(el.deleteObjectButton, () => {
	if (canvasEditor.selected) {
		canvasEditor.options.onDelete(canvasEditor.selected);
	}
});
editorClick(el.multiSelectButton, () => {
	canvasEditor.multiple = !canvasEditor.multiple;
	el.multiSelectButton.setAttribute("data-pressed", String(canvasEditor.multiple));
});
editorClick(el.editObjectButton, () => {
	if (canvasEditor.selected) {
		editCanvasObject(canvasEditor.selected);
	}
});
bindEditorInput(el.textColor, () => changeTextStyle(true));
editorClick(el.textColorButton, () => {
	if (el.textColorButton.disabled) return;
	delete el.textColor.dataset.mixed;
	el.textColor.classList.remove("mixed-color");
	el.textColor.value = textColorChoice;
	syncColorIndicator(el.textColor);
	return changeTextStyle(true);
}, true);
for (const button of textFormatButtons) button.addEventListener("click", () => changeRangeFormat(button.dataset.textFormat));
bindEditorInput(textBackground, value => changeRangeFormat("background", value));
document.addEventListener("pointerdown", flushEditorInputs, true);
editorClick(el.textWrap, () => changeParagraph(!currentTextStyle().wrap), true);
for (const button of textAlignButtons) editorClick(button, () => { if (!button.disabled) return changeTextAlignment(button.dataset.textAlign); }, true);
bindEditorInput(el.textLineHeight, () => changeParagraph(undefined, "lineHeight"));
editorClick(el.paragraphButton, () => {
	const item = currentTextStyle(), editing = canvasEditor.input;
	const target = editing ? !editing.item.draft && !editing.item.selectionIDs ? snapshotEditorTarget(editing.item, [editing.item]) : null
		: item === state.textDefaults ? null : snapshotEditorTarget();
	state.paragraphTarget = editing ? { mode: "input", target }
		: item === state.textDefaults ? { mode: "defaults" }
		: target ? { mode: "object", target } : null;
	if (!state.paragraphTarget) return;
	for (const key of ["leftIndent", "rightIndent", "firstLineIndent"]) {
		const mixed = Boolean(editing?.rich || item.richText || item.items) && item[key] === undefined;
		el[key].required = !mixed;
		el[key].placeholder = mixed ? "混合" : "";
		el[key].value = mixed ? "" : item[key] || 0;
	}
	el.paragraphStatus.textContent = "";
	el.paragraphPanel.showModal();
}, true);
el.paragraphCancel.addEventListener("click", () => el.paragraphPanel.close());
el.paragraphPanel.addEventListener("close", () => {
	if (!el.paragraphPanel.open) state.paragraphTarget = null;
	canvasEditor.input?.input.focus({ preventScroll: true });
});
editorClick(el.documentAddButton, () => openCreatePanel(false, true));
editorClick(el.documentImportButton, () => openImportPanel(true));
editorClick(el.documentManageButton, openDocumentManagement);
resourceElements.ManageButton.addEventListener("click", openResourceManagement);
resourceElements.Close.addEventListener("click", () => resourceElements.Panel.close());
resourceElements.Form.addEventListener("submit", event => event.preventDefault());
resourceElements.Panel.addEventListener("close", () => {
	rememberResourceView();
	resourceManager.sequence++;
	if (resourceManager.requestID) cancelOperation(resourceManager.requestID);
	releaseResourcePreview();
});
resourceElements.List.closest(".resource-list-container").addEventListener("scroll", renderResourceWindow, {passive: true});
new ResizeObserver(renderResourceWindow).observe(resourceElements.List.closest(".resource-list-container"));
resourceElements.List.addEventListener("keydown", event => {
	if (resourceManager.busy) return;
	const items = resourceManager.filteredItems, index = items.indexOf(resourceManager.selected);
	const target = { ArrowDown: Math.min(items.length - 1, index + 1), ArrowUp: Math.max(0, index - 1), Home: 0, End: items.length - 1 }[event.key];
	if (target == null || !items[target]) return;
	event.preventDefault();
	const sequence = state.openSeq;
	chooseManagedResource(items[target]).then(() => {
		if (!resourceElements.Panel.open || sequence !== state.openSeq || items !== resourceManager.filteredItems || resourceManager.selected !== items[target]) return;
		const container = resourceElements.List.closest(".resource-list-container");
		const height = parseFloat(getComputedStyle(resourceElements.List).getPropertyValue("--resource-row-height"));
		const viewport = container.clientHeight - container.querySelector(".resource-heading").offsetHeight;
		const top = target * height;
		if (top < container.scrollTop) container.scrollTop = top;
		else if (top + height > container.scrollTop + viewport) container.scrollTop = top + height - viewport;
		renderResourceWindow();
		resourceElements.List.querySelector(`[data-index="${target}"]`)?.focus({preventScroll: true});
	});
});
resourceElements.Reference.addEventListener("change", () => resourceTask(syncResourceReference));
resourceElements.ReferenceGroup.addEventListener("change", () => resourceTask(() => loadManagedReferences(Number(resourceElements.ReferenceGroup.value) * 100)));
resourceElements.Page.addEventListener("change", () => resourceTask(() => loadResourceTargets("")));
resourceElements.Object.addEventListener("change", updateResourceControls);
resourceElements.Pick.addEventListener("click", () => resourceTask(beginResourcePick));
resourceElements.Preview.addEventListener("click", () => resourceTask(previewManagedResource));
resourceElements.Export.addEventListener("click", () => {
	const item = resourceManager.selected;
	if (item) downloadResource({ id: JSON.stringify([item.kind, item.id]), fileName: resourceFileName(item) }, "ofdgoExportResource", "资源");
});
resourceElements.Locate.addEventListener("click", () => resourceTask(locateManagedResource));
resourceElements.Add.addEventListener("click", () => {
	if (!state.editing) return;
	const kind = resourceManager.kind;
	if (kind === "Font") openFontFile(el.fontInput);
	else if (kind === "Image") {
		const tab = documentTab(), scope = documentPanelScope(tab.state);
		openInsertPanel();
		documentDialogs.request(el.insertPanel, tab).then(() => {
			if (isForegroundDocument(tab) && scope === documentPanelScope(tab.state) && resourceElements.Panel.open && tab.resources.kind === "Image") resourceElements.Add.focus({preventScroll: true});
		});
	}
	else if (kind === "Attachment") openAttachmentDialog("add");
	else if (kind === "ColorSpace" || kind === "DrawParam") openResourceSettings(kind, "");
	else chooseResourceFile("add");
});
resourceElements.Replace.addEventListener("click", async () => {
	const tab = documentTab(), item = resourceManager.selected;
	if (!state.editing || !item) return;
	if (item.kind === "ColorSpace" || item.kind === "DrawParam") {
		await openResourceSettings(item.kind, item.id);
	} else if (item.kind === "Font") {
		const font = state.doc.fonts?.find(font => font.id === item.id) || {id: item.id, fontName: item.name, embedded: Boolean(item.file)};
		await openFontBinding(font);
		if (isForegroundDocument(tab) && !fontBindingElements.Panel.open && resourceElements.Panel.open) await resourceTask(loadManagedResources);
	} else chooseResourceFile("replace");
});
resourceElements.Rename.addEventListener("click", () => {
	const item = resourceManager.selected;
	if (item?.kind === "Attachment") openAttachmentDialog("rename", item);
});
resourceElements.Delete.addEventListener("click", () => resourceTask(async () => {
	const item = resourceManager.selected;
	if (!item) return;
	const message = item.kind === "Attachment" ? `删除附件“${item.name}”？相关附件链接将一并移除。` : `删除资源“${item.name}”？`;
	if (await requestConfirmation(message)) await changeManagedResource("delete", item);
}));
for (const [button, action] of [[resourceElements.Bind, "bind"], [resourceElements.Unbind, "unbind"]]) {
	button.addEventListener("click", () => resourceTask(() => changeManagedResource(action, resourceManager.selected)));
}
resourceElements.File.addEventListener("change", () => resourceTask(async () => {
	const request = resourceManager.fileAction, file = resourceElements.File.files[0];
	if (!file) return;
	try {
		if (!request || request.sequence !== state.openSeq || !state.editing) return;
		await changeManagedResource(request.action, request.item, file);
	} finally {
		resourceElements.File.value = "";
		await releaseNative(file);
	}
}));
for (const dialog of [fontBindingElements.Panel, el.attachmentDialog]) {
	dialog.addEventListener("close", () => { if (resourceElements.Panel.open) resourceTask(loadManagedResources); });
}
editorClick(el.versionManageButton, openVersionManagement, false, false);
el.versionClose.addEventListener("click", () => el.versionPanel.close());
el.versionPanel.addEventListener("cancel", event => { if (el.versionForm.inert) event.preventDefault(); });
el.versionPanel.addEventListener("close", () => {
	if (!el.versionPanel.open) {
		state.versionManagement = null;
		el.versionList.replaceChildren();
		el.versionName.value = el.versionStatus.textContent = "";
	}
});
el.versionForm.addEventListener("submit", event => event.preventDefault());
el.versionName.addEventListener("input", updateVersionControls);
for (const [button, action] of [[el.versionAdd, "add"], [el.versionRename, "rename"], [el.versionDefault, "default"], [el.versionDelete, "delete"], [el.versionSelect, "select"]]) {
	button.addEventListener("click", () => changeVersion(action));
}
el.versionList.addEventListener("keydown", event => {
	const manager = state.versionManagement;
	if (!manager?.entries || manager.loading || document.body.hasAttribute("data-busy")) return;
	let index = manager.entries.findIndex(entry => entry.id === manager.id);
	if (event.key === "ArrowUp") index--;
	else if (event.key === "ArrowDown") index++;
	else if (event.key === "Home") index = 0;
	else if (event.key === "End") index = manager.entries.length - 1;
	else return;
	event.preventDefault();
	selectManagedVersion(manager.entries[Math.max(0, Math.min(index, manager.entries.length - 1))].id, true);
});
document.querySelector("#confirmCancel").addEventListener("click", () => el.confirmPanel.close("cancel"));
el.documentClose.addEventListener("click", () => el.documentPanel.close());
el.documentPanel.addEventListener("cancel", event => { if (el.documentForm.inert) event.preventDefault(); });
el.documentPanel.addEventListener("close", () => {
	if (!el.documentPanel.open) {
		state.documentManagement = null;
		el.documentList.replaceChildren();
		el.documentStatus.textContent = "";
	}
});
el.documentList.addEventListener("keydown", event => {
	if (!state.documentManagement || !["ArrowUp", "ArrowDown", "Home", "End"].includes(event.key)) return;
	event.preventDefault();
	const count = state.doc.documents.length, index = state.documentManagement.index;
	selectManagedDocument(event.key === "Home" ? 0 : event.key === "End" ? count - 1
		: Math.max(0, Math.min(count - 1, index + (event.key === "ArrowUp" ? -1 : 1))), true);
});
editorClick(el.documentDeleteButton, async () => {
	const index = managedDocumentIndex(), entry = state.doc.documents[index];
	if (await requestConfirmation(`删除文档“${entry.title || "未命名"}”？`)) return changeDocument("ofdgoChangeDocument", null, "delete", index);
});
editorClick(el.documentUpButton, () => {
	const index = managedDocumentIndex();
	return changeDocument("ofdgoChangeDocument", null, "move", index, index - 1);
});
editorClick(el.documentDownButton, () => {
	const index = managedDocumentIndex();
	return changeDocument("ofdgoChangeDocument", null, "move", index, index + 1);
});
editorClick(el.infoButton, () => {
	state.infoDocumentIndex = managedDocumentIndex();
	const info = state.documentManagement?.entries?.[state.infoDocumentIndex] || state.doc;
	for (const key of INFO_FIELDS) setInfoInput(el[`info${key[0].toUpperCase()}${key.slice(1)}`], info[key] || "");
	el.infoKeywordRows.replaceChildren();
	for (const keyword of info.keywords || []) addInfoRow(el.infoKeywordRows, [keyword]);
	el.infoCustomRows.replaceChildren();
	for (const [index, field] of (info.customData || []).entries()) addInfoRow(el.infoCustomRows, [field.Name, field.Value], index);
	el.infoStatus.textContent = "";
	el.infoPanel.showModal();
});
el.infoCancel.addEventListener("click", () => el.infoPanel.close());
el.infoPanel.addEventListener("cancel", event => { if (el.infoForm.inert) event.preventDefault(); });
el.infoPanel.addEventListener("close", () => { if (!el.infoPanel.open) state.infoDocumentIndex = null; });
el.infoKeywordAdd.addEventListener("click", () => addInfoRow(el.infoKeywordRows, [""]));
el.infoCustomAdd.addEventListener("click", () => addInfoRow(el.infoCustomRows, ["", ""]));
el.infoForm.addEventListener("submit", async event => {
	event.preventDefault();
	const owner = documentTab();
	const info = Object.fromEntries(INFO_FIELDS.map(key => [key, infoInputValue(el[`info${key[0].toUpperCase()}${key.slice(1)}`])]));
	info.keywords = [...el.infoKeywordRows.children].map(row => infoInputValue(row.children[0]));
	info.customData = [...el.infoCustomRows.children].map(row => ({Name: infoInputValue(row.children[0]), Value: infoInputValue(row.children[1]), Source: row.sourceIndex}));
	if (await changeDocument("ofdgoUpdateInfo", null, JSON.stringify(info), state.infoDocumentIndex)) {
		if (!isForegroundDocument(owner)) owner.state.infoDocumentIndex = null;
		documentDialogs.closeFor(owner, el.infoPanel);
	}
});

function setInfoInput(input, value) {
	input.defaultValue = value;
	input.value = value;
	input.dataset.initialValue = input.value;
}

function infoInputValue(input) {
	return input.value === input.dataset.initialValue ? input.defaultValue : input.value;
}

function addInfoRow(container, values, sourceIndex) {
	const row = document.createElement("div");
	row.sourceIndex = sourceIndex;
	row.className = values.length === 1 ? "info-keyword-row" : "info-custom-row";
	for (const [index, value] of values.entries()) {
		const input = document.createElement("textarea");
		input.rows = 1;
		setInfoInput(input, value);
		input.placeholder = values.length === 1 ? "关键词" : index === 0 ? "属性名" : "属性值";
		row.append(input);
	}
	const remove = document.createElement("button");
	remove.type = "button";
	remove.className = "icon-button remove-button";
	remove.title = values.length === 1 ? "删除词条" : "删除属性";
	remove.addEventListener("click", () => row.remove());
	row.append(remove);
	container.append(row);
}
el.annotationClose.addEventListener("click", () => el.annotationNote.close());
el.annotationNote.addEventListener("close", () => { state.annotationEdit = null; });
el.redactCancel.addEventListener("click", () => el.redactPanel.close());
el.redactPanel.addEventListener("cancel", event => { if (el.redactForm.inert || redactSubmitting) event.preventDefault(); });
el.redactPanel.addEventListener("close", () => { state.redactRequest = null; el.redactStatus.textContent = ""; });
el.redactForm.addEventListener("submit", submitRedactForm);
el.objectPicker.addEventListener("close", () => { if (!el.objectPicker.open) el.objectPickerList.replaceChildren(); });
editorSelect(el.penTool, tool => {
	penToolMode = tool;
	canvasEditor.select(null);
	activateDrawingTool(tool);
});
editorSelect(el.annotationTool, async (kind, tab) => {
	if (kind === "seal") { openStampLibraryPanel(); return; }
	if (kind === "objects") { openObjectPicker(); return; }
	let selected = canvasEditor.selected;
	if (selected?.parent?.startsWith("annotation:")) {
		const id = selected.parent.split("/")[0];
		selected = { ...state.pageCache.get(selected.index)?.objects.find(item => item.id === id), index: selected.index, id, type: "Annotation" };
	}
	const openSeq = state.openSeq, sessionSeq = state.sessionSeq;
	const current = () => isForegroundDocument(tab) && openSeq === state.openSeq && sessionSeq === state.sessionSeq && state.editing && !document.body.hasAttribute("data-busy");
	if (kind === "details" || kind === "replace") {
		if (selected?.type !== "Annotation") { setStatus("请先选择注解"); return; }
		try {
			const info = await callWASM("ofdgoReadAnnotation", selected.index, selected.id);
			if (!current()) return;
			if (kind === "details") editAnnotationDetails({ ...selected, ...info });
			else if (!info?.texts?.length) setStatus("该注解不含可替换文字");
			else openAnnotationCreate(kind, selected.index, null, selected, info);
		} catch (error) { if (current()) showError(error, false); }
		return;
	}
	if (kind === "link" && selected?.annotationType === "Link") {
		try {
			const info = await callWASM("ofdgoReadAnnotation", selected.index, selected.id);
			if (!current()) return;
			openAnnotationCreate(kind, selected.index, selected, selected, info);
		} catch (error) { if (current()) showError(error, false); }
	} else {
		updateControls();
		if (kind === "watermark") openAnnotationCreate(kind, state.pageIndex);
		else {
			canvasEditor.select(null);
			toggleDrawingTool(`annotation:${kind}`);
		}
	}
});
annotationFields.CreateCancel.addEventListener("click", () => { if (!annotationFields.CreateForm.inert) el.annotationCreate.close(); });
el.annotationCreate.addEventListener("cancel", event => { if (annotationFields.CreateForm.inert) event.preventDefault(); });
el.annotationCreate.addEventListener("close", () => {
	if (!state.annotationCreate?.picking) {
		releaseNative(Array.from(annotationFields.Image.files || []));
		annotationFields.Image.value = "";
		state.annotationCreate = null;
	}
});
annotationFields.Content.addEventListener("change", updateAnnotationFields);
annotationFields.Height.addEventListener("input", () => { state.annotationCreate.height = annotationFields.Height.value; });
annotationFields.LinkKind.addEventListener("change", updateAnnotationFields);
annotationFields.Old.addEventListener("change", () => { annotationFields.Text.value = annotationFields.Old.value; });
annotationFields.Tile.addEventListener("change", () => {
	annotationFields.Placement.value = "page";
	state.annotationCreate.area = null;
	updateAnnotationFields();
});
annotationFields.Placement.addEventListener("change", () => {
	if (annotationFields.Placement.value === "custom") pickWatermarkArea();
	else state.annotationCreate.area = null;
});
annotationFields.Pick.addEventListener("click", pickWatermarkArea);
annotationFields.Scope.addEventListener("change", updateAnnotationFields);
annotationFields.CreateForm.addEventListener("submit", async event => {
	event.preventDefault();
	const owner = documentTab(), entry = state.annotationCreate;
	if (!entry || !annotationFields.CreateForm.reportValidity() || document.body.hasAttribute("data-busy")) return;
	const openSeq = state.openSeq, imageFiles = Array.from(annotationFields.Image.files || []);
	const value = key => annotationFields[key].value;
	const image = entry.kind === "stamp" || entry.kind === "watermark" && value("Content") === "image";
	let font = null, data = null;
	try {
		if (image) data = await normalizeImageBytes(annotationFields.Image.files[0]);
		if (entry.kind === "watermark" && !image || entry.kind === "replace" && value("Font") === "current") {
			let choice = state.textDefaults.fontChoice || state.textFonts[Number(fontPicker.value)];
			if (!choice || choice.disabled) {
				if (!state.textFontInitialized) await initializeTextFont(owner);
				if (!isForegroundDocument(owner) || openSeq !== owner.state.openSeq || owner.state.annotationCreate !== entry) return;
				choice = state.textDefaults.fontChoice || state.textFonts[Number(fontPicker.value)];
			}
			if (!choice || choice.disabled) throw new Error("请先选择可用字体");
			font = await readTextFont(choice);
		}
		if (entry.kind === "link") {
			if (value("LinkKind") === "uri" && !value("Address").trim()) throw new Error("请输入链接地址");
			if (value("LinkKind") === "page") {
				const targetPage = Number(value("Target"));
				if (!Number.isInteger(targetPage) || targetPage < 1 || targetPage > (state.doc?.pageCount || 0)) throw new Error("请输入有效目标页码");
			}
		}
		if (!isForegroundDocument(owner) || openSeq !== owner.state.openSeq || owner.state.annotationCreate !== entry) return;
		const options = { kind: entry.kind, id: entry.item?.id.replace("annotation:", "") || "", text: value("Text"), old: value("Old"),
			creator: value("Author"), pages: entry.kind === "watermark" && value("Scope") !== "custom"
				? value("Scope") === "all" ? `1-${state.doc.pageCount}` : String(entry.index + 1) : value("Pages"),
			uri: value("Address"), target: value("LinkKind") === "page" ? Number(value("Target")) : 0,
			x: Number(value("X")), y: Number(value("Y")), width: entry.kind === "note" ? 5 : Number(value("Width")), height: entry.kind === "note" ? 5 : Number(value("Height")),
			angle: Number(value("Angle")), alpha: Math.round((100 - Number(value("Opacity"))) * 255 / 100), tile: value("Tile") === "tile",
			...(entry.kind === "watermark" && value("Tile") === "tile" ? { gap: Number(value("Gap")) } : {}),
			area: entry.kind === "watermark" && value("Placement") === "custom" ? entry.area : null,
			size: state.textDefaults.size, color: entry.kind === "highlight" ? value("Color") : state.textDefaults.color };
		if (entry.kind === "link" && entry.item) {
			options.base = entry.info?.linkBase || "";
			options.keep = value("LinkKind") === "keep" || value("LinkKind") === entry.info?.linkKind
				&& (value("LinkKind") === "uri" ? value("Address") === entry.info.linkURI : Number(value("Target")) === entry.info.linkPage);
		}
		if (await changeDocument("ofdgoWriteAnnotation", null, entry.index, JSON.stringify(options), font, data)) {
			const foreground = isForegroundDocument(owner);
			documentDialogs.closeFor(owner, el.annotationCreate);
			if (!foreground) {
				releaseNative(imageFiles);
				owner.state.annotationCreate = null;
			} else if (!canvasEditor.input && !formDialogOpen()) {
				canvasEditor.focus();
			}
		}
	} catch (error) { if (isForegroundDocument(owner) && openSeq === owner.state.openSeq) el.annotationCreateStatus.textContent = error.message; }
});
el.annotationForm.addEventListener("submit", async event => {
	if (!state.annotationEdit) return;
	event.preventDefault();
	const owner = documentTab(), fromSummary = state.annotationEdit.fromSummary;
	if (await changeAnnotations(state.annotationEdit, "update", el.annotationRemark.value, el.annotationCreator.value)) {
		if (!isForegroundDocument(owner)) owner.state.annotationEdit = null;
		documentDialogs.closeFor(owner, el.annotationNote);
		if (isForegroundDocument(owner)) {
			if (fromSummary) showNavigation(el.annotationsTab);
			if (!canvasEditor.input && !formDialogOpen()) canvasEditor.focus();
		}
	}
});
el.paragraphForm.addEventListener("submit", async event => {
	event.preventDefault();
	if (document.body.hasAttribute("data-busy") || !el.paragraphForm.reportValidity()) return;
	const target = state.paragraphTarget, tab = documentTab();
	const indents = Object.fromEntries(["leftIndent", "rightIndent", "firstLineIndent"].filter(key => el[key].value !== "").map(key => [key, Number(el[key].value)]));
	try {
		if (canvasEditor.input) {
			if (!await changeInputParagraph(indents)) return;
		} else if (target?.mode === "defaults") {
			Object.assign(state.textDefaults, indents);
		} else if (target?.target) {
			const resolved = resolveEditorTarget(target.target);
			if (!resolved || resolved.stale) {
				if (!isForegroundDocument(tab)) tab.state.paragraphTarget = null;
				documentDialogs.closeFor(tab, el.paragraphPanel);
				return;
			}
			const saved = await saveTextParagraphs(resolved.item, indents);
			if (!saved) return;
		} else {
			if (!isForegroundDocument(tab)) tab.state.paragraphTarget = null;
			documentDialogs.closeFor(tab, el.paragraphPanel);
			return;
		}
		if (!isForegroundDocument(tab)) tab.state.paragraphTarget = null;
		documentDialogs.closeFor(tab, el.paragraphPanel);
		if (isForegroundDocument(tab) && !canvasEditor.input && !formDialogOpen()) canvasEditor.focus();
	} catch (error) {
		if (isForegroundDocument(tab) && el.paragraphPanel.open) el.paragraphStatus.textContent = error.message;
	}
});
bindEditorInput(el.textSpacing, () => changeParagraph(undefined, "letterSpacing"));
el.shapeWidth.addEventListener("focus", () => { el.shapeWidth.defaultValue = el.shapeWidth.value; });
for (const input of [el.shapeWidth, el.textLineHeight, el.textSpacing]) {
	input.addEventListener("keydown", (event) => {
		if (event.isComposing) return;
		if (event.key === "Enter" || event.key === "Escape") {
			event.preventDefault();
			event.stopPropagation();
			if (event.repeat) return;
			if (event.key === "Escape") {
				const control = editorInputs.get(input);
				control.pending = null;
				control.handled = true;
				updateObjectControls(canvasEditor.selected, true);
				if (input === el.shapeWidth && canvasEditor.selected?.type !== "PathObject" && canvasEditor.selected?.type !== "TableObject") {
					input.value = input.defaultValue;
				}
				input.blur();
			} else {
				input.dispatchEvent(new Event("change"));
			}
		}
	});
}
editorClick(el.copyObjectButton, () => {
	const item = canvasEditor.selected;
	if (!item) {
		return;
	}
	return changeDocument("ofdgoCopyObjects", { ...item, id: canvasEditor.items().map(member => member.id) }, 3, 3);
});
editorSelect(el.objectOrder, action => {
	const item = canvasEditor.selected;
	if (!item) return;
	return changeDocument("ofdgoOrderObjects", { ...item, id: canvasEditor.items().map(member => member.id) }, action);
});
editorSelect(el.objectAlign, alignment => {
	if (canvasEditor.selected) {
		return changeDocument(canvasEditor.selected.items ? "ofdgoAlignObjects" : "ofdgoAlignObject", canvasEditor.selected, alignment);
	}
});
editorSelect(el.objectDistribute, axis => {
	if (!el.objectDistribute.disabled && canvasEditor.selected && state.objectDistribution?.axes?.includes(axis)) {
		return changeDocument("ofdgoDistributeObjects", canvasEditor.selected, axis);
	}
});
for (const [select, method] of [[el.objectRotate, "ofdgoRotateObjects"], [el.objectFlip, "ofdgoFlipObjects"]]) {
	editorSelect(select, value => {
		const item = canvasEditor.selected;
		if (!item || canvasEditor.crop) return;
		return changeDocument(method, { ...item, id: canvasEditor.items().map(member => member.id) },
			select === el.objectRotate ? Number(value) : value);
	});
}
el.cropImageButton.addEventListener("click", async () => {
	if (document.body.hasAttribute("data-busy")) return;
	if (canvasEditor.crop) return canvasEditor.commitCrop();
	const tab = documentTab();
	if (hasPendingCanvasEdit() && !await commitPendingEdit(tab, { requireEditing: true })) return;
	const item = canvasEditor.selected;
	if (isForegroundDocument(tab) && item?.type === "ImageObject") return startImageCrop(item);
});
editorSelect(el.imageFit, mode => {
	const item = canvasEditor.selected;
	if (item?.type === "ImageObject" && !canvasEditor.crop) return changeDocument("ofdgoFitImage", item, mode);
});
el.resetCropButton.addEventListener("click", async () => {
	if (document.body.hasAttribute("data-busy")) return;
	if (canvasEditor.crop) {
		canvasEditor.closeCrop();
		return;
	}
	const tab = documentTab();
	if (hasPendingCanvasEdit() && !await commitPendingEdit(tab, { requireEditing: true })) return;
	const item = canvasEditor.selected;
	if (!isForegroundDocument(tab) || !item) return;
	if (item?.scoped) return changeDocument("ofdgoResetCompositeCrop", item);
	if (canEditObject(item, "resetCrop")) return changeDocument("ofdgoResetImageCrop", item);
	if (item?.imageBounds) return canvasEditor.options.onCrop(item, item.imageBounds);
});
for (const [button, direction, command] of [[el.undoButton, -1, "ofdgoUndo"], [el.redoButton, 1, "ofdgoRedo"]]) {
	button.addEventListener("click", async () => {
		const owner = documentTab(), content = documentContentKey(state);
		const active = () => isForegroundDocument(owner) && content === documentContentKey(state) && owner.state.editing && !document.body.hasAttribute("data-busy");
		if (!active()) return;
		const flushed = flushEditorInputs();
		if (flushed && (await flushed === false || !active())) return;
		if (canvasEditor.input?.rich || canvasEditor.input?.source) { canvasEditor.textUndo(direction); return; }
		if (direction < 0 && canvasEditor.discardPendingNudge()) return;
		if (!await canvasEditor.flushInk() || !active()) return;
		if (!await canvasEditor.commitNudge() || !active() || !await canvasEditor.commitText() || !active() || !await canvasEditor.commitCrop() || !active()) return;
		await changeDocument(command);
	});
}
for (const [button, tool] of [[el.drawLineButton, "line"]]) {
	editorClick(button, () => toggleDrawingTool(tool));
}
editorClick(el.shapeButton, () => toggleDrawingTool(shapeToolMode));
editorSelect(el.shapeTool, tool => {
	shapeToolMode = tool;
	activateDrawingTool(tool);
	updateControls();
});
editorClick(el.arrowButton, () => toggleDrawingTool(arrowToolMode));
editorClick(el.penButton, () => {
	canvasEditor.select(null);
	toggleDrawingTool(penToolMode);
});
editorClick(el.eraseButton, () => toggleDrawingTool(el.eraseMode.value));
el.eraseMode.addEventListener("change", async () => {
	const tab = documentTab();
	if (hasPendingCanvasEdit() && !await commitPendingEdit(tab, { requireEditing: true })) return;
	if (isForegroundDocument(tab) && state.editing && !document.body.hasAttribute("data-busy")) {
		activateDrawingTool(el.eraseMode.value);
	}
});
for (const button of [el.shapeFill, el.shapeStroke]) {
	button.addEventListener("click", () => {
		if (button.disabled || !state.editing || state.exporting || document.body.hasAttribute("data-busy")) return;
		changeShapeStyle({ target: button });
	});
}
for (const input of [el.shapeFillColor, el.shapeStrokeColor, el.shapeWidth]) bindEditorInput(input, () => changeShapeStyle({ target: input }));
for (const input of [el.textColor, textBackground, el.shapeFillColor, el.shapeStrokeColor]) syncColorIndicator(input);
el.addPageButton.addEventListener("change", async () => {
	const action = el.addPageButton.value;
	el.addPageButton.value = "";
	if (!action) return;
	const owner = documentTab(), content = documentContentKey(state);
	const active = () => isForegroundDocument(owner) && content === documentContentKey(state) && owner.state.editing && !document.body.hasAttribute("data-busy");
	if (!active()) return;
	await waitLightEdit(owner);
	if (!active()) return;
	const flushed = flushEditorInputs();
	if (flushed && (await flushed === false || !active())) return;
	if (!await canvasEditor.flushInk() || !active()) return;
	if ((canvasEditor.nudge || canvasEditor.nudgeCommit) && (!await canvasEditor.commitNudge() || !active())) return;
	if (canvasEditor.input && (!await canvasEditor.commitText() || !active())) return;
	if ((canvasEditor.crop || canvasEditor.cropCommit) && (!await canvasEditor.commitCrop() || !active())) return;
	await waitLightEdit(owner);
	if (!active()) return;
	if (action === "import") { openImportPanel(); return; }
	if (action === "images") { openCreatePanel(true); return; }
	const page = pageView.currentPageInfo();
	return changeDocument("ofdgoChangePage", null, "add", state.pageIndex, page.width, page.height);
});
el.importCancel.addEventListener("click", () => {
	if (state.importing) cancelExport();
	else if (!el.importForm.inert && !documentTab().importLoadingSeq) el.importPanel.close();
});
el.importPanel.addEventListener("cancel", event => {
	if (state.importing) { event.preventDefault(); cancelExport(); }
	else if (el.importForm.inert || documentTab().importLoadingSeq) event.preventDefault();
});
function clearImportState(tab) {
	const target = tab.state, previous = target.importFile;
	target.importSeq++;
	target.importFile = null;
	target.importPageCount = 0;
	target.importDocumentCount = 0;
	target.importDocumentMode = false;
	target.importEncrypted = false;
	releaseNative(previous);
	if (!tab.closed && target.ready) callTabWASM(tab, "ofdgoClearImport").catch(() => {});
}
el.importPanel.addEventListener("close", () => {
	clearImportState(documentTab());
	el.importForm.reset();
});
el.importFile.addEventListener("change", loadImportFile);
el.importRange.addEventListener("change", () => {
	updateImportControls();
	if (!el.importPages.disabled) el.importPages.focus();
});
el.importDocuments.addEventListener("change", () => updateImportControls());
el.importForm.addEventListener("submit", async event => {
	event.preventDefault();
	if (document.body.hasAttribute("data-busy") || !(state.importDocumentMode ? state.importDocumentCount : state.importPageCount) || !el.importForm.reportValidity()) return;
	const owner = documentTab(), importSeq = owner.state.importSeq;
	const position = state.importDocumentMode ? managedDocumentIndex() + 1 : { before:state.pageIndex, after:state.pageIndex+1, first:0, last:state.doc.pageCount }[el.importPosition.value];
	const options = [];
	if (state.importEncrypted) {
		if (!await requestConfirmation(state.doc.encryption?.encrypted ? "按目标文档的加密策略导入，是否继续？" : "目标未加密，导入内容将按明文保存，是否继续？")) return;
		if (!isForegroundDocument(owner) || owner.closed || importSeq !== owner.state.importSeq) return;
		options.push(true);
	}
	const range = el.importRange.value === "custom" ? state.importDocumentMode ? selectedImportDocuments() : el.importPages.value : "";
	if (state.importDocumentMode && el.importRange.value === "custom" && !range) return;
	const saved = state.importDocumentMode
		? await changeDocument("ofdgoImportDocuments", null, range, position, state.importEncrypted)
		: await changeDocument("ofdgoImportPages", null, range, position, el.importOutlines.checked, ...options);
	if (saved) {
		const foreground = isForegroundDocument(owner);
		documentDialogs.closeFor(owner, el.importPanel);
		if (!foreground) clearImportState(owner);
		else if (!canvasEditor.input && !formDialogOpen()) canvasEditor.focus();
	}
});
editorClick(el.copyPageButton, () => changeSelectedPages("copy"));
editorClick(el.deletePageButton, () => changeSelectedPages("delete"));
editorClick(el.movePagePrevButton, () => changeSelectedPages("move", -1));
editorClick(el.movePageNextButton, () => changeSelectedPages("move", 1));
editorClick(el.pageSettingsButton, openPagePanel);
editorClick(el.batchPagesButton, openBatchPages);
function openBatchPages() {
	el.batchPageAction.value = "copy";
	el.batchPagesTitle.textContent = "复制页面";
	el.batchPagesSubmit.textContent = "复制";
	el.batchPagePositionRow.hidden = true;
	el.batchPageRotateRow.hidden = true;
	el.batchPageCropRows.hidden = true;
	el.batchPagePosition.value = "after";
	el.batchPageAngle.value = "90";
	el.batchCropTop.value = el.batchCropBottom.value = el.batchCropLeft.value = el.batchCropRight.value = "0";
	el.batchPageRange.value = selectedPageRange();
	el.batchPagesStatus.textContent = "";
	el.batchPagesPanel.showModal();
	el.batchPageRange.select();
}
el.batchPagesCancel.addEventListener("click", () => el.batchPagesPanel.close());
el.batchPageAction.addEventListener("change", () => {
	const action = el.batchPageAction.value;
	el.batchPagesSubmit.textContent = { copy: "复制", move: "移动", rotate: "旋转", crop: "裁剪", delete: "删除", save: "另存" }[action];
	el.batchPagesTitle.textContent = `${el.batchPagesSubmit.textContent}页面`;
	el.batchPagePositionRow.hidden = action !== "move";
	el.batchPageRotateRow.hidden = action !== "rotate";
	el.batchPageCropRows.hidden = action !== "crop";
});
el.batchPagesForm.addEventListener("submit", async event => {
	event.preventDefault();
	if (document.body.hasAttribute("data-busy") || !el.batchPagesForm.reportValidity()) return;
	const owner = documentTab();
	const args = [el.batchPageAction.value, el.batchPageRange.value];
	if (args[0] === "save") {
		const seq = owner.state.openSeq;
		try {
			const indices = await callTabWASM(owner, "ofdgoParsePageRange", args[1]);
			if (isForegroundDocument(owner) && seq === owner.state.openSeq && el.batchPagesPanel.open && await exportFile(true, indices, "ofd")) documentDialogs.closeFor(owner, el.batchPagesPanel);
		} catch (err) {
			if (isForegroundDocument(owner) && seq === owner.state.openSeq) el.batchPagesStatus.textContent = err.message;
		}
		return;
	}
	if (args[0] === "move") args.push({ before: state.pageIndex, after: state.pageIndex + 1, first: 0, last: state.doc.pageCount }[el.batchPagePosition.value]);
	if (args[0] === "rotate") args.push(Number(el.batchPageAngle.value));
	if (args[0] === "crop") args.push(Number(el.batchCropTop.value) || 0, Number(el.batchCropRight.value) || 0, Number(el.batchCropBottom.value) || 0, Number(el.batchCropLeft.value) || 0);
	if (await changeDocument("ofdgoBatchPages", null, ...args)) {
		documentDialogs.closeFor(owner, el.batchPagesPanel);
		if (isForegroundDocument(owner) && !canvasEditor.input && !formDialogOpen()) canvasEditor.focus();
	}
});
editorClick(el.objectStyleButton, openObjectStyle);
editorClick(el.objectBoundsButton, openObjectBounds);
for (const [button, ungroup] of [[el.groupObjectsButton, false], [el.ungroupObjectButton, true]]) {
	button.addEventListener("click", async () => {
		const owner = documentTab();
		const resolved = resolveEditorTarget(state.styleTarget);
		if (!resolved || resolved.stale) { el.objectStylePanel.close(); return; }
		if (ungroup && resolved.items.some(member => member.richText)) return;
		if (await changeDocument("ofdgoGroupObjects", { ...resolved.item, id: resolved.items.map(member => member.id) }, ungroup)) {
			if (!isForegroundDocument(owner)) owner.state.styleTarget = null;
			documentDialogs.closeFor(owner, el.objectStylePanel);
			if (isForegroundDocument(owner) && !canvasEditor.input && !formDialogOpen()) canvasEditor.focus();
		}
	});
}
el.arrowTool.addEventListener("change", async () => {
	const tab = documentTab(), content = documentContentKey(state);
	const current = () => isForegroundDocument(tab) && state.editing && content === documentContentKey(state) && !document.body.hasAttribute("data-busy");
	const tool = el.arrowTool.value;
	el.arrowTool.value = "";
	if (!current()) return;
	await waitLightEdit(tab);
	if (!current()) return;
	if (!await canvasEditor.flushInk() || !current()) return;
	if ((canvasEditor.nudge || canvasEditor.nudgeCommit) && (!await canvasEditor.commitNudge() || !current())) return;
	if (await canvasEditor.commitText() && current() && await canvasEditor.commitCrop() && current()) {
		await waitLightEdit(tab);
		if (!current()) return;
		if (tool === "arrow" || tool === "double-arrow") arrowToolMode = tool;
		const item = canvasEditor.selected;
		if (lineShape(item?.shape)) {
			const box = item.geometry;
			await changeDocument("ofdgoReshapeLine", item, box.x, box.y, box.width, box.height, tool);
			return;
		}
		activateDrawingTool(tool);
		updateControls();
	}
});
el.copyStyleButton.addEventListener("click", async () => {
	const tab = documentTab(), state = tab.state;
	const resolved = resolveEditorTarget(state.styleTarget);
	if (!resolved || resolved.stale) { el.objectStylePanel.close(); return; }
	const item = resolved.item, seq = state.openSeq;
	if (resolved.items.length !== 1 || !canCopyStyle(item)) return;
	setBusy(true, "", 0, "", tab);
	try {
		await callTabWASM(tab, "ofdgoCaptureStyle", item.index, item.id, objectParent(item));
		if (!tab.closed) state.styleClipboard = item.type;
		if (isForegroundDocument(tab) && seq === state.openSeq) el.objectStylePanel.close();
	} catch (err) { if (isForegroundDocument(tab) && seq === state.openSeq) el.objectStyleStatus.textContent = err.message; }
	finally { setBusy(false, "", 0, "", tab); }
});
el.pasteStyleButton.addEventListener("click", async () => {
	const owner = documentTab();
	const resolved = resolveEditorTarget(state.styleTarget);
	if (!resolved || resolved.stale) { el.objectStylePanel.close(); return; }
	if (resolved.items.some(member => member.richText)) return;
	if (await changeDocument("ofdgoPasteStyle", { ...resolved.item, id: resolved.items.map(member => member.id) })) {
		if (!isForegroundDocument(owner)) owner.state.styleTarget = null;
		documentDialogs.closeFor(owner, el.objectStylePanel);
		if (isForegroundDocument(owner) && !canvasEditor.input && !formDialogOpen()) canvasEditor.focus();
	}
});
el.exportSelectionButton.addEventListener("click", async () => {
	const owner = documentTab();
	if (owner.exportingSelection) return;
	const resolved = resolveEditorTarget(state.styleTarget);
	if (!resolved || resolved.stale) { el.objectStylePanel.close(); return; }
	const allowDecrypted = !state.doc.encryption?.encrypted || await requestConfirmation("所选对象将按明文导出为单页OFD，是否继续？");
	if (!allowDecrypted || !isForegroundDocument(owner) || owner.exportingSelection) return;
	owner.exportingSelection = true;
	el.objectStyleForm.inert = true;
	try {
		const res = await callTabWASM(owner, "ofdgoExportSelection", resolved.item.index, resolved.items.map(member => member.id), allowDecrypted);
		if (!res?.bytes) return;
		const base = (owner.state.fileName || owner.state.doc?.title || "文档").replace(/\.[^.]+$/, "");
		downloadBytes(res.bytes, "application/ofd", `${base}-选区.ofd`);
		if (!isForegroundDocument(owner)) owner.state.styleTarget = null;
		documentDialogs.closeFor(owner, el.objectStylePanel);
		if (isForegroundDocument(owner)) setStatus("已导出所选对象为单页OFD");
	} catch (err) {
		if (isForegroundDocument(owner)) el.objectStyleStatus.textContent = err.message;
	} finally {
		owner.exportingSelection = false;
		if (isForegroundDocument(owner)) el.objectStyleForm.inert = document.body.hasAttribute("data-busy");
	}
});
el.pasteIntoButton.addEventListener("click", async () => {
	const owner = documentTab();
	const resolved = resolveEditorTarget(state.styleTarget);
	if (!resolved || resolved.stale) { el.objectStylePanel.close(); return; }
	const clip = workspace.objectClipboard;
	if (!clip || state.objectClipboardToken !== clip.token) {
		el.objectStyleStatus.textContent = "剪贴板为空，请先复制对象";
		return;
	}
	if (!await clip.ready || !isForegroundDocument(owner)) return;
	const canPasteIntoSelected = resolved.items.length === 1 && resolved.items[0].type === "CompositeObject" && !resolved.items[0].richText && canEditObject(resolved.items[0], "children");
	const targetParent = canPasteIntoSelected ? resolved.items[0].id : pasteScopeParent(resolved.item);
	let dx = 3, dy = 3;
	if (canPasteIntoSelected && clip.bounds) {
		const host = resolved.items[0];
		dx = host.x + host.width / 2 - (clip.bounds.x + clip.bounds.width / 2);
		dy = host.y + host.height / 2 - (clip.bounds.y + clip.bounds.height / 2);
	}
	const args = targetParent ? [resolved.item.index, clip.token, dx, dy, targetParent] : [resolved.item.index, clip.token, dx, dy];
	if (await changeDocument("ofdgoPasteObjects", null, ...args)) {
		if (!isForegroundDocument(owner)) owner.state.styleTarget = null;
		documentDialogs.closeFor(owner, el.objectStylePanel);
		if (isForegroundDocument(owner) && !canvasEditor.input && !formDialogOpen()) canvasEditor.focus();
	}
});
el.objectBoundsCancel.addEventListener("click", () => el.objectBoundsPanel.close());
el.objectBoundsPanel.addEventListener("close", () => { if (!el.objectBoundsPanel.open) state.boundsTarget = null; });
for (const input of [el.objectWidth, el.objectHeight]) input.addEventListener("input", () => {
	if (!el.objectAspect.checked || !input.value || el.objectWidth.disabled || el.objectHeight.disabled) return;
	const box = state.boundsOriginal;
	if (!(box?.width > 1e-6 && box?.height > 1e-6)) return;
	if (input === el.objectWidth) setObjectDimension(el.objectHeight, Number(input.value) * box.height / box.width);
	else setObjectDimension(el.objectWidth, Number(input.value) * box.width / box.height);
});
el.objectAspect.addEventListener("change", () => {
	const box = state.boundsOriginal;
	if (el.objectAspect.checked && box?.width > 1e-6 && box?.height > 1e-6) {
		setObjectDimension(el.objectHeight, objectDimension(el.objectWidth) * box.height / box.width);
	}
});
el.objectBoundsForm.addEventListener("submit", async event => {
	event.preventDefault();
	const owner = documentTab();
	const resolved = resolveEditorTarget(state.boundsTarget);
	if (!resolved || resolved.stale) { el.objectBoundsPanel.close(); return; }
	const { item, items } = resolved;
	const values = [el.objectX, el.objectY, el.objectWidth, el.objectHeight].map(objectDimension);
	const orig = state.boundsOriginal;
	const angle = Number(el.objectAngle.value) || 0;
	const skewX = Number(el.objectSkewX.value) || 0;
	const skewY = Number(el.objectSkewY.value) || 0;
	if (values.some(value => !Number.isFinite(value)) || !Number.isFinite(angle) || !Number.isFinite(skewX) || !Number.isFinite(skewY)) {
		el.objectBoundsStatus.textContent = "请输入有效数值";
		return;
	}
	const isLine = lineShape(item.shape);
	if (!isLine && !(values[2] > 1e-6 && values[3] > 1e-6)) {
		el.objectBoundsStatus.textContent = "宽高必须大于0";
		return;
	}
	if (isLine && !(Math.hypot(values[2], values[3]) > 1e-6)) {
		el.objectBoundsStatus.textContent = "长度必须大于0";
		return;
	}
	const deltaAngle = angle - (orig.angle || 0);
	const boundsChanged = Math.abs(values[0] - orig.x) > 1e-6 || Math.abs(values[1] - orig.y) > 1e-6
		|| Math.abs(values[2] - orig.width) > 1e-6 || Math.abs(values[3] - orig.height) > 1e-6;
	const angleChanged = Math.abs(deltaAngle) > 1e-6;
	const skewChanged = Math.abs(skewX) > 1e-6 || Math.abs(skewY) > 1e-6;
	const idsItem = { ...item, id: items.map(member => member.id) };
	let saved = true;
	if (angleChanged && !boundsChanged && !skewChanged) {
		saved = await changeDocument("ofdgoRotateObjects", idsItem, deltaAngle);
	} else if (isLine && boundsChanged && angleChanged && !skewChanged) {
		let px = values[0], py = values[1], dx = values[2], dy = values[3];
		if (item.geometry.width < 0) { px += dx; dx = -dx; }
		else if (item.geometry.width === 0) dx = 0;
		if (item.geometry.height < 0) { py += dy; dy = -dy; }
		else if (item.geometry.height === 0) dy = 0;
		const rad = deltaAngle * Math.PI / 180, cos = Math.cos(rad), sin = Math.sin(rad);
		const mx = px + dx / 2, my = py + dy / 2, hx = dx / 2, hy = dy / 2;
		const rx = hx * cos - hy * sin, ry = hx * sin + hy * cos;
		saved = await changeDocument("ofdgoReshapeObject", item, mx - rx, my - ry, rx * 2, ry * 2);
	} else if (skewChanged || boundsChanged && angleChanged) {
		const normalizeBox = member => {
			const g = member.geometry;
			return g && lineShape(member.shape) ? { x: Math.min(g.x, g.x + g.width), y: Math.min(g.y, g.y + g.height), width: Math.abs(g.width), height: Math.abs(g.height) } : member.bounds || member;
		};
		const before = selectionBounds(items.map(normalizeBox));
		const sx = boundsChanged && orig.width > 1e-6 ? values[2] / orig.width : 1;
		const sy = boundsChanged && orig.height > 1e-6 ? values[3] / orig.height : 1;
		if (boundsChanged && (Math.abs(sx) < 1e-6 || Math.abs(sy) < 1e-6)) {
			el.objectBoundsStatus.textContent = "宽高必须大于0";
			return;
		}
		if (boundsChanged && Math.abs(sx - sy) > 1e-6 && !item.shape && !item.oriented && !canEditObject(item, "stretch")) {
			el.objectBoundsStatus.textContent = "该对象不支持非等比缩放";
			return;
		}
		const rad = deltaAngle * Math.PI / 180;
		const cos = Math.cos(rad), sin = Math.sin(rad);
		const kx = Math.tan(skewX * Math.PI / 180), ky = Math.tan(skewY * Math.PI / 180);
		if (!Number.isFinite(kx) || !Number.isFinite(ky) || Math.abs(1 - kx * ky) <= 1e-4) {
			el.objectBoundsStatus.textContent = "倾斜角度组合无效";
			return;
		}
		const a1 = cos + kx * sin, b1 = ky * cos + sin, c1 = -sin + kx * cos, d1 = -ky * sin + cos;
		if (item.oriented) {
			const frame = item.oriented, bx = frame.box.x, by = frame.box.y;
			const fMat = new DOMMatrix(frame.matrix);
			const fInv = fMat.inverse();
			const dtx = boundsChanged ? values[0] - orig.x : 0;
			const dty = boundsChanged ? values[1] - orig.y : 0;
			const localMat = new DOMMatrix().translate(bx, by).scale(sx, sy).translate(-bx, -by);
			const reshapeMat = new DOMMatrix().translate(dtx, dty).multiply(fMat).multiply(localMat).multiply(fInv);
			const origCenter = fMat.transformPoint(new DOMPoint(bx + frame.box.width / 2, by + frame.box.height / 2));
			const center = reshapeMat.transformPoint(origCenter);
			const rotSkew = new DOMMatrix([a1, b1, c1, d1, center.x - (a1 * center.x + c1 * center.y), center.y - (b1 * center.x + d1 * center.y)]);
			const finalMat = rotSkew.multiply(reshapeMat);
			saved = await changeDocument("ofdgoTransformMatrix", idsItem, finalMat.a, finalMat.b, finalMat.c, finalMat.d, finalMat.e, finalMat.f);
		} else {
			const tx = boundsChanged ? values[0] - orig.x * sx : 0;
			const ty = boundsChanged ? values[1] - orig.y * sy : 0;
			const cx = (before.x + before.width / 2) * sx + tx;
			const cy = (before.y + before.height / 2) * sy + ty;
			const e0 = cx + a1 * (tx - cx) + c1 * (ty - cy);
			const f0 = cy + b1 * (tx - cx) + d1 * (ty - cy);
			saved = await changeDocument("ofdgoTransformMatrix", idsItem, a1 * sx, b1 * sx, c1 * sy, d1 * sy, e0, f0);
		}
	} else if (boundsChanged) {
		if (item.oriented) {
			const [a, b, c, d, e, f] = item.oriented.matrix, determinant = a * d - b * c;
			const x = values[0] - e, y = values[1] - f;
			saved = await changeDocument("ofdgoReshapeObject", item, (d * x - c * y) / determinant, (a * y - b * x) / determinant, values[2] / Math.hypot(a, b), values[3] / Math.hypot(c, d), true);
		} else if (item.shape) {
			if (lineShape(item.shape)) {
				if (item.geometry.width < 0) { values[0] += values[2]; values[2] = -values[2]; }
				else if (item.geometry.width === 0) values[2] = 0;
				if (item.geometry.height < 0) { values[1] += values[3]; values[3] = -values[3]; }
				else if (item.geometry.height === 0) values[3] = 0;
			}
			saved = await changeDocument("ofdgoReshapeObject", item, ...values);
		} else saved = await changeDocument("ofdgoResizeObjects", idsItem, ...values);
	}
	if (saved) {
		if (!isForegroundDocument(owner)) owner.state.boundsTarget = null;
		documentDialogs.closeFor(owner, el.objectBoundsPanel);
		if (isForegroundDocument(owner) && !canvasEditor.input && !formDialogOpen()) canvasEditor.focus();
	}
});
el.objectStyleCancel.addEventListener("click", () => { if (!el.objectStyleForm.inert) el.objectStylePanel.close(); });
el.objectStylePanel.addEventListener("cancel", event => { if (el.objectStyleForm.inert) event.preventDefault(); });
el.objectStylePanel.addEventListener("close", () => { if (!el.objectStylePanel.open && !settings.suspended) state.styleTarget = null; });
el.borderEnabled.addEventListener("change", () => {
	if (!state.borderOriginal) return;
	if (!el.borderEnabled.checked) {
		state.borderOriginal.unlocked = true;
	} else if (state.borderOriginal.unlocked && el.borderColor.disabled) {
		el.borderColor.disabled = false;
		el.borderColor.hidden = false;
		el.borderColorOriginal.hidden = true;
	}
});
el.textReflow.addEventListener("click", reflowCanvasText);
el.objectLinkKind.addEventListener("change", updateObjectLinkFields);
el.gradientKind.addEventListener("change", () => {
	const hasGradient = el.gradientKind.value === "linear" || el.gradientKind.value === "radial";
	el.gradientControls.hidden = !hasGradient;
	el.gradientAngle.disabled = el.gradientKind.value !== "linear";
	for (const input of el.gradientStops.querySelectorAll("input")) input.disabled = !hasGradient;
});
el.gradientTarget.addEventListener("change", () => {
	state.gradientForms[state.gradientTarget].form = gradientForm();
	loadGradientForm(el.gradientTarget.value);
});
el.patternTarget.addEventListener("change", () => {
	state.patternForms[state.patternTarget] = patternForm();
	loadPatternForm(el.patternTarget.value);
});
el.gradientAdd.addEventListener("click", () => addGradientStop(50, "#808080", 0));
el.objectDash.addEventListener("change", () => {
	el.objectDashRow.hidden = el.objectDash.value !== "custom";
	el.objectDashPattern.required = !el.objectDashRow.hidden;
});
el.objectStyleForm.addEventListener("submit", async event => {
	event.preventDefault();
	const owner = documentTab();
	const resolved = resolveEditorTarget(state.styleTarget);
	if (!resolved || resolved.stale) { el.objectStylePanel.close(); return; }
	if (!el.objectGradientFields.hidden) {
		state.gradientForms[state.gradientTarget].form = gradientForm();
		for (const target of ["fill", "stroke"]) {
			const entry = state.gradientForms[target];
			if (!entry) continue;
			const { form, original } = entry;
			if ((form.kind === "linear" || form.kind === "radial") && JSON.stringify(form) !== original && form.stops.length < 2) {
				if (el.gradientTarget.value !== target) {
					el.gradientTarget.value = target;
					loadGradientForm(target);
				}
				el.objectStyleStatus.textContent = "至少保留两个色标";
				return;
			}
		}
	}
	const style = readObjectStyle(resolved.item);
	if (await changeDocument("ofdgoStyleObjects", { ...resolved.item, id: resolved.items.map(member => member.id) }, style)) {
		if (!isForegroundDocument(owner)) owner.state.styleTarget = null;
		documentDialogs.closeFor(owner, el.objectStylePanel);
		if (isForegroundDocument(owner) && !canvasEditor.input && !formDialogOpen()) canvasEditor.focus();
	}
});
el.outlineCancel.addEventListener("click", () => el.outlinePanel.close());
el.structureManage.addEventListener("click", openStructureDialog);
editorClick(el.signatureClear, () => changeDocument("ofdgoChangeSignature", null, "clear", ""));
document.querySelector("#structureCancel").addEventListener("click", () => el.structureDialog.close());
el.structureEntry.addEventListener("change", refreshStructureNodes);
el.structureNodeSelect.addEventListener("change", refreshStructureFields);
el.structureAction.addEventListener("change", refreshStructureFields);
document.querySelector("#structureAttributeAdd").addEventListener("click", () => addStructureAttribute());
document.querySelector("#structureReferenceAdd").addEventListener("click", () => addStructureReference());
document.querySelector("#structureSelection").addEventListener("click", () => {
	const items = canvasEditor.items();
	if (!items.length) { el.structureStatus.textContent = "尚未选择图元"; return; }
	const page = state.doc.pages[items[0].index];
	addStructureReference({ pageId: page.id, objectIds: items.map(item => item.id) });
});
el.structureXMLFile.addEventListener("change", async () => {
	const file = el.structureXMLFile.files?.[0];
	if (!file) return;
	try {
		el.structureXML.value = await file.text();
		el.structureStatus.textContent = "";
	} catch (err) {
		el.structureStatus.textContent = err.message;
	} finally {
		el.structureXMLFile.value = "";
		await releaseNative(file);
	}
});
el.structureForm.addEventListener("submit", async event => {
	event.preventDefault();
	if (!state.editing || document.body.hasAttribute("data-busy")) return;
	const owner = documentTab();
	const index = Number(el.structureEntry.value), path = JSON.parse(el.structureNodeSelect.value || "[]");
	if (index >= 0 && state.doc.structures?.[index]?.internal) return;
	const action = index === -2 ? "importXML" : index < 0 ? "create" : el.structureAction.value;
	el.structureStatus.textContent = "";
	if (action === "importXML" || action === "updateXML") {
		const xml = el.structureXML.value;
		if (!xml.trim()) { el.structureStatus.textContent = "请输入源码"; el.structureXML.focus(); return; }
		const payload = action === "importXML"
			? { action, typeId: el.structureXMLType.value, namespace: el.structureXMLNamespace.value, xml }
			: { action, index, xml };
		const saved = await changeDocument("ofdgoChangeStructure", null, JSON.stringify(payload));
		if (saved) documentDialogs.closeFor(owner, el.structureDialog);
		return;
	}
	let original = state.doc.structures?.[index]?.root;
	for (const part of path) original = original?.children?.[part];
	const text = action === "update" && original?.text?.replace(/\r\n?/g, "\n") === el.structureText.value
		? original.text : el.structureText.value;
	const node = { name: el.structureName.value, namespace: el.structureNamespace.value, text,
		attributes: [...el.structureAttributes.children].map(row => ({ name: row.querySelector('[name="name"]').value, namespace: row.querySelector('[name="namespace"]').value, value: row.querySelector('[name="value"]').value })) };
	const references = [...el.structureReferences.children].map(row => ({ pageId: row.querySelector('[name="page"]').value,
		objectIds: row.querySelector('[name="ids"]').value.split(/[,\s]+/u).filter(Boolean) })).filter(ref => ref.objectIds.length);
	const saved = await changeDocument("ofdgoChangeStructure", null, JSON.stringify({ action, index, path, typeId: el.structureType.value, node, references }));
	if (saved) documentDialogs.closeFor(owner, el.structureDialog);
});
el.outlineForm.addEventListener("submit", async event => {
	event.preventDefault();
	const owner = documentTab();
	const path = state.outlineAction === "add" ? JSON.parse(el.outlineParent.value) : state.outlineSelection;
	const page = el.outlinePage.value === "" ? -1 : Number(el.outlinePage.value) - 1;
	const saved = state.outlineAction === "move"
		? await changeDocument("ofdgoMoveOutline", null, state.outlineSelection, JSON.parse(el.outlineParent.value), Number(el.outlinePosition.value) - 1)
		: await changeDocument("ofdgoChangeOutline", null, state.outlineAction, path, el.outlineTitle.value, page);
	if (saved) documentDialogs.closeFor(owner, el.outlinePanel);
});
el.outlineParent.addEventListener("change", updateOutlinePosition);
el.pageCancel.addEventListener("click", () => el.pagePanel.close());
el.pageWidth.addEventListener("input", updatePageDirection);
el.pageHeight.addEventListener("input", updatePageDirection);
for (const radio of [el.pagePortrait, el.pageLandscape]) {
	radio.addEventListener("change", () => {
		const width = Number(el.pageWidth.value), height = Number(el.pageHeight.value);
		if (Number.isFinite(width) && Number.isFinite(height) && Math.abs(width - height) <= 1e-6) {
			updatePageDirection();
			return;
		}
		[el.pageWidth.value, el.pageHeight.value] = [el.pageHeight.value, el.pageWidth.value];
		updatePageDirection();
	});
}
for (const control of [el.pageRotateNone, el.pageRotateCW, el.pageRotateCCW, el.pageRotate180, el.pageCropTop, el.pageCropBottom, el.pageCropLeft, el.pageCropRight]) {
	control.addEventListener("input", syncPagePanelRequired);
	control.addEventListener("change", syncPagePanelRequired);
}
el.pageForm.addEventListener("submit", async (event) => {
	event.preventDefault();
	const owner = documentTab();
	el.pageStatus.textContent = "";
	const indexes = selectedPageIndexes();
	const pages = indexes.map(index => state.doc.pages[index]).filter(Boolean);
	if (!pages.length) return;
	const range = selectedPageRange();
	const angle = Number(pageRotateValue());
	const top = Number(el.pageCropTop.value) || 0;
	const right = Number(el.pageCropRight.value) || 0;
	const bottom = Number(el.pageCropBottom.value) || 0;
	const left = Number(el.pageCropLeft.value) || 0;
	if (top < 0 || right < 0 || bottom < 0 || left < 0) {
		el.pageStatus.textContent = "裁切边距不能为负数";
		return;
	}
	const hasCrop = top > 0 || right > 0 || bottom > 0 || left > 0;
	const widthVal = el.pageWidth.value.trim();
	const heightVal = el.pageHeight.value.trim();
	const partialSize = (widthVal === "") !== (heightVal === "");
	if (partialSize) {
		el.pageStatus.textContent = "请同时填写页面宽度和高度";
		return;
	}
	const sizeChanged = widthVal !== "" && heightVal !== "" && (widthVal !== el.pagePanel.dataset.initWidth || heightVal !== el.pagePanel.dataset.initHeight);
	const resizeWidth = Number(widthVal);
	const resizeHeight = Number(heightVal);
	if ((sizeChanged || angle === 0 && !hasCrop) && (!Number.isFinite(resizeWidth) || !Number.isFinite(resizeHeight) || resizeWidth <= 0 || resizeHeight <= 0)) {
		el.pageStatus.textContent = "页面宽高必须大于0";
		return;
	}
	if (hasCrop) {
		for (const page of pages) {
			let w = sizeChanged ? resizeWidth : page.width;
			let h = sizeChanged ? resizeHeight : page.height;
			if (Math.abs(angle) === 90) [w, h] = [h, w];
			if (left + right >= w || top + bottom >= h) {
				el.pageStatus.textContent = "裁切边距超出页面尺寸";
				return;
			}
		}
	}
	const syncPageBase = () => {
		if (!isForegroundDocument(owner) || !el.pagePanel.open) return;
		const currentPages = selectedPageIndexes().map(index => state.doc?.pages[index]).filter(Boolean);
		if (currentPages.length) {
			for (const [input, key] of [[el.pageWidth, "width"], [el.pageHeight, "height"]]) {
				const same = currentPages.every(page => page[key] === currentPages[0][key]);
				input.value = same ? String(currentPages[0][key]) : "";
				input.placeholder = same ? "" : "混合";
			}
			el.pagePanel.dataset.initWidth = el.pageWidth.value;
			el.pagePanel.dataset.initHeight = el.pageHeight.value;
		}
		updatePageDirection();
		syncPagePanelRequired();
	};
	let saved = true;
	const changeCount = Number(sizeChanged) + Number(angle !== 0) + Number(hasCrop);
	if (changeCount === 0) {
		saved = await changeDocument("ofdgoBatchPages", null, "resize", range, resizeWidth, resizeHeight);
	} else if (changeCount > 1) {
		const cfg = {};
		if (sizeChanged) { cfg.width = resizeWidth; cfg.height = resizeHeight; }
		if (angle !== 0) cfg.angle = angle;
		if (hasCrop) cfg.margins = { top, right, bottom, left };
		saved = await changeDocument("ofdgoBatchPages", null, "configure", range, cfg);
	} else if (sizeChanged) {
		saved = await changeDocument("ofdgoBatchPages", null, "resize", range, resizeWidth, resizeHeight);
	} else if (angle !== 0) {
		saved = await changeDocument("ofdgoBatchPages", null, "rotate", range, angle);
	} else if (hasCrop) {
		saved = await changeDocument("ofdgoBatchPages", null, "crop", range, top, right, bottom, left);
	}
	if (saved) {
		if (isForegroundDocument(owner) && el.pagePanel.open) {
			if (angle !== 0) el.pageRotateNone.checked = true;
			if (hasCrop) el.pageCropTop.value = el.pageCropBottom.value = el.pageCropLeft.value = el.pageCropRight.value = "0";
			syncPageBase();
		}
		documentDialogs.closeFor(owner, el.pagePanel);
		if (isForegroundDocument(owner) && !canvasEditor.input && !formDialogOpen()) canvasEditor.focus();
	}
});
el.aboutButton.addEventListener("click", openAboutPanel);
el.associationSection.addEventListener("click", changeFileAssociation);
el.aboutPanel.addEventListener("pointerdown", event => { aboutBackdrop = event.target === el.aboutPanel; });
el.aboutPanel.addEventListener("click", event => {
	if (aboutBackdrop && event.target === el.aboutPanel) el.aboutPanel.close();
	aboutBackdrop = false;
});
el.ofdButton.addEventListener("click", openOFDFile);
el.closeButton.addEventListener("pointerdown", event => event.preventDefault());
el.closeButton.addEventListener("click", () => closeDocument().catch(error => showError(error, false)));
batchElements.Button.addEventListener("click", async () => {
	const tab = documentTab();
	if (hasPendingCanvasEdit() && !await commitPendingEdit(tab)) return;
	if (!isForegroundDocument(tab)) return;
	documentDialogs.detachOther(batchElements.Panel);
	updateBatchControls();
	batchElements.Panel.showModal();
	renderBatchList(true);
});
batchElements.List.addEventListener("change", event => {
	const row = event.target.closest("tr[data-batch-index]");
	const item = row ? batch.items[Number(row.dataset.batchIndex)] : null;
	if (!item || batch.running) return;
	if (event.target.matches("input")) item.pages = event.target.value;
	else if (event.target.matches("select")) item.format = event.target.value;
	else return;
	item.details = [];
	if (row.nextElementSibling?.classList.contains("convert-details")) row.nextElementSibling.remove();
	batchStatus(item, "pending", "待转");
	batchElements.Status.textContent = "";
	setBatchProgress(0, 1);
	updateBatchControls();
});
batchElements.List.addEventListener("click", event => {
	const button = event.target.closest(".remove-button");
	if (!button || batch.running) return;
	const row = button.closest("tr[data-batch-index]");
	const index = row ? Number(row.dataset.batchIndex) : -1;
	if (index < 0 || index >= batch.items.length) return;
	const [removed] = batch.items.splice(index, 1);
	releaseNative(removed?.file);
	batchElements.Status.textContent = "";
	setBatchProgress(0, 1);
	renderBatchList(true);
});
batchElements.List.closest(".convert-table").addEventListener("scroll", () => {
	if (batch.items.length <= 80 || batch.renderFrame) return;
	batch.renderFrame = requestAnimationFrame(() => { batch.renderFrame = 0; renderBatchList(false); });
});
batchElements.Add.addEventListener("click", () => batchElements.Input.click());
batchElements.Input.addEventListener("change", () => { addBatchFiles(batchElements.Input.files); batchElements.Input.value = ""; });
batchElements.Clear.addEventListener("click", () => {
	const files = batch.items.map(item => item.file);
	batch.items = [];
	releaseNative(files);
	renderBatchList();
	batchElements.Status.textContent = "";
	setBatchProgress(0, 1);
});
batchElements.Format.addEventListener("change", updateBatchControls);
batchElements.Destination.addEventListener("change", updateBatchControls);
batchElements.DPI.addEventListener("change", updateBatchControls);
batchElements.Close.addEventListener("click", () => batchElements.Panel.close());
batchElements.Cancel.addEventListener("click", cancelBatch);
batchElements.Form.addEventListener("submit", event => { event.preventDefault(); runBatch(); });
batchElements.Panel.addEventListener("dragover", event => {
	event.preventDefault();
	if (!nativeHost) event.stopPropagation();
	event.dataTransfer.dropEffect = workspace.closing || batch.running || documentDialogs.applicationOpen() ? "none" : "copy";
});
batchElements.Panel.addEventListener("drop", event => {
	event.preventDefault();
	if (nativeHost) return;
	event.stopPropagation();
	if (!batch.running) addBatchFiles(event.dataTransfer.files);
});
batchElements.Destination.querySelector('[value="directory"]').disabled = !nativeHost && !window.showDirectoryPicker;
batchElements.Destination.value = nativeHost || window.showDirectoryPicker ? "directory" : "archive";
fontBindingElements.Cancel.addEventListener("click", () => fontBindingElements.Panel.close());
fontBindingElements.Panel.addEventListener("close", () => { fontBinding.font = null; fontBinding.choices = []; fontBinding.sequence++; fontBindingElements.File.value = ""; });
fontBindingElements.Source.addEventListener("change", () => {
	if (fontBindingElements.Source.value === "file") {
		fontBindingElements.File.ownerTab = documentTab();
		fontBindingElements.Source.value = "";
		fontBindingElements.File.click();
	}
});
fontBindingElements.File.addEventListener("change", async () => {
	const tab = fontBindingElements.File.ownerTab || documentTab(), wasmSeq = tab.state.wasmSeq;
	delete fontBindingElements.File.ownerTab;
	const file = fontBindingElements.File.files[0];
	const binding = isForegroundDocument(tab) ? fontBinding : tab.fontBinding;
	if (!file || !binding || tab.closed) return;
	const sequence = ++binding.sequence;
	const current = () => !tab.closed && wasmSeq === tab.state.wasmSeq && sequence === (isForegroundDocument(tab) ? fontBinding : tab.fontBinding)?.sequence;
	const update = action => {
		if (!current()) return;
		if (isForegroundDocument(tab)) action();
		else documentDialogs.updateFor(tab, fontBindingElements.Panel, () => { if (current() && isForegroundDocument(tab)) action(); });
	};
	if (isForegroundDocument(tab)) fontBindingElements.File.value = "";
	try {
		const data = new Uint8Array(await file.arrayBuffer());
		if (!current()) return;
		const faces = await callTabWASM(tab, "ofdgoFontFaces", data);
		update(() => {
			for (const face of faces) {
				const value = String(fontBinding.choices.length);
				fontBinding.choices.push({ data, index: face.index });
				fontBindingElements.Source.add(new Option(face.fullName || face.family || file.name, value));
				if (faces.length === 1) fontBindingElements.Source.value = value;
			}
			fontBindingElements.Status.textContent = faces.length > 1 ? "请选择字体" : "";
		});
	} catch (err) { update(() => { fontBindingElements.Status.textContent = err.message; }); }
	finally { await releaseNative(file); }
});
fontBindingElements.Form.addEventListener("submit", async event => {
	event.preventDefault();
	const tab = documentTab(), wasmSeq = tab.state.wasmSeq;
	const font = fontBinding.font, sequence = fontBinding.sequence;
	const current = () => !tab.closed && wasmSeq === tab.state.wasmSeq && sequence === (isForegroundDocument(tab) ? fontBinding : tab.fontBinding)?.sequence;
	const update = action => {
		if (tab.closed) return;
		if (isForegroundDocument(tab)) action();
		else documentDialogs.updateFor(tab, fontBindingElements.Panel, () => { if (!tab.closed && isForegroundDocument(tab)) action(); });
	};
	if (!font || document.body.hasAttribute("data-busy") || !fontBindingElements.Form.reportValidity()) return;
	const choice = fontBinding.choices[Number(fontBindingElements.Source.value)];
	fontBindingElements.Form.inert = true;
	let closed = false;
	try {
		let data = null;
		if (!font.embedded) {
			if (!choice) throw new Error("请选择字体");
			data = choice.data ? (await callTabWASM(tab, "ofdgoFontFace", choice.data, choice.index || 0)).bytes : await readTextFont(choice, tab);
		}
		if (!current() || !isForegroundDocument(tab)) return;
		if (await changeDocument("ofdgoChangeFontBinding", null, font.id, font.embedded ? 2 : 1, data)) {
			if (current()) {
				closed = true;
				if (!isForegroundDocument(tab)) {
					tab.fontBinding.font = null;
					tab.fontBinding.choices = [];
					tab.fontBinding.sequence++;
				}
				documentDialogs.closeFor(tab, fontBindingElements.Panel);
			}
		}
	} catch (err) { update(() => { if (current()) fontBindingElements.Status.textContent = fontBindingError(err.message); }); }
	finally {
		if (isForegroundDocument(tab)) {
			if (current() || !fontBindingElements.Panel.open) fontBindingElements.Form.inert = false;
		} else if (!closed) {
			update(() => { if (current() || !fontBindingElements.Panel.open) fontBindingElements.Form.inert = false; });
		}
	}
});
el.newButton.addEventListener("click", openCreatePanel);
el.editButton.addEventListener("click", toggleEditor);
el.editButton.addEventListener("pointerdown", (event) => {
	if (canvasEditor.input) event.preventDefault();
});
el.createCancel.addEventListener("click", () => state.imageImporting ? cancelExport() : el.createPanel.close());
el.createPanel.addEventListener("cancel", event => {
	if (state.imageImporting) { event.preventDefault(); cancelExport(); }
});
el.createPanel.addEventListener("close", () => { releaseCreateImages(documentTab()); el.createImages.value = ""; el.createImageList.replaceChildren(); });
el.createMode.addEventListener("change", () => {
	el.createSize.value = el.createMode.value === "images" ? "image" : "a4";
	applyCreatePaper();
});
el.createSize.addEventListener("change", applyCreatePaper);
for (const input of [el.createWidth, el.createHeight]) input.addEventListener("input", () => updateCreateDirection(true));
el.createMargin.addEventListener("input", updateCreateImagePreviews);
for (const radio of [el.createPortrait, el.createLandscape]) radio.addEventListener("change", () => {
	[el.createWidth.value, el.createHeight.value] = [el.createHeight.value, el.createWidth.value];
	updateCreateDirection();
});
el.createImageAdd.addEventListener("click", () => {
	createImagePicker = { tab: documentTab(), queue: state.createImageQueue };
	el.createImages.click();
});
el.createImages.addEventListener("change", addCreateImages);
el.createImages.addEventListener("cancel", () => { createImagePicker = null; });
el.createImageOrder.addEventListener("change", event => { state.createImageQueue.order = event.target.value; sortCreateImages(); });
el.createImageList.addEventListener("click", event => {
	const row = event.target.closest("[data-image-id]");
	if (!row || state.imageImporting) return;
	state.createImageQueue.selected = Number(row.dataset.imageId);
	if (event.target.closest(".remove-button")) removeCreateImage();
	else updateCreateImageSelection();
});
el.createImageList.addEventListener("keydown", event => {
	const row = event.target.closest("[data-image-id]"), queue = state.createImageQueue;
	if (!row || event.ctrlKey || event.metaKey || event.shiftKey) return;
	const index = queue.entries.findIndex(entry => entry.id === Number(row.dataset.imageId));
	if (["ArrowUp", "ArrowDown", "Home", "End"].includes(event.key)) {
		event.preventDefault();
		queue.selected = queue.entries[index].id;
		if (event.altKey && event.key.startsWith("Arrow")) moveCreateImage(event.key === "ArrowUp" ? -1 : 1);
		else {
			const next = event.key === "Home" ? 0 : event.key === "End" ? queue.entries.length - 1 : Math.max(0, Math.min(queue.entries.length - 1, index + (event.key === "ArrowUp" ? -1 : 1)));
			queue.selected = queue.entries[next].id;
			updateCreateImageSelection();
		}
		focusCreateImage();
	} else if (event.key === "Delete" && !event.altKey) {
		event.preventDefault();
		queue.selected = queue.entries[index].id;
		removeCreateImage();
		focusCreateImage();
	}
});
el.createImageList.addEventListener("dragstart", event => {
	const row = event.target.closest("[data-image-id]");
	if (!row || state.imageImporting) { event.preventDefault(); return; }
	state.createImageQueue.drag = Number(row.dataset.imageId);
	event.dataTransfer.effectAllowed = "move";
	event.dataTransfer.setData("application/x-ofdgo-image", row.dataset.imageId);
});
el.createImageList.addEventListener("dragover", event => {
	if (state.createImageQueue?.drag == null || !event.dataTransfer.types.includes("application/x-ofdgo-image")) return;
	event.preventDefault();
	event.dataTransfer.dropEffect = "move";
	const row = event.target.closest("[data-image-id]");
	for (const item of el.createImageList.children) delete item.dataset.drop;
	if (row) row.dataset.drop = event.clientY < row.getBoundingClientRect().top + row.offsetHeight / 2 ? "before" : "after";
});
el.createImageList.addEventListener("drop", event => {
	const queue = state.createImageQueue, row = event.target.closest("[data-image-id]");
	if (queue?.drag == null || !event.dataTransfer.types.includes("application/x-ofdgo-image")) return;
	event.preventDefault();
	const from = queue.entries.findIndex(entry => entry.id === queue.drag);
	let to = row ? queue.entries.findIndex(entry => entry.id === Number(row.dataset.imageId)) + (row.dataset.drop === "after" ? 1 : 0) : queue.entries.length;
	if (to > from) to--;
	queue.selected = queue.drag;
	queue.drag = null;
	reorderCreateImage(from, to);
});
el.createImageList.addEventListener("dragend", () => {
	if (state.createImageQueue) state.createImageQueue.drag = null;
	for (const row of el.createImageList.children) delete row.dataset.drop;
});
el.createForm.addEventListener("submit", createDocument);
editorClick(el.insertTextButton, toggleTextTool);
editorClick(el.insertImageButton, () => openInsertPanel());
el.insertCancel.addEventListener("click", () => el.insertPanel.close());
el.insertPanel.addEventListener("close", () => {
	releaseNative(Array.from(el.insertImage.files || []));
	el.insertImage.value = "";
	state.insertObject = null;
});
el.insertForm.addEventListener("submit", insertObject);
el.saveButton.addEventListener("click", () => exportFile(true, null, "ofd", false));
el.saveAsButton.addEventListener("click", () => exportFile(true, null, "ofd", true));
editorClick(el.encryptSaveButton, openEncryptionPanel);
el.signButton.addEventListener("click", async () => {
	const tab = documentTab();
	if (!state.doc || document.body.hasAttribute("data-busy")) return;
	if (hasPendingCanvasEdit() && !await commitPendingEdit(tab)) return;
	if (!isForegroundDocument(tab) || !state.doc || document.body.hasAttribute("data-busy")) return;
	releaseFormFiles(el.signForm);
	el.signForm.reset();
	el.signForm.querySelectorAll("input, select, button[type=submit]").forEach(input => { input.disabled = false; });
	el.signCancel.disabled = false;
	el.signPages.value = state.editing && state.pageSelection.size ? selectedPageRange() : String(state.pageIndex + 1);
	el.signStatus.textContent = "";
	updateSignPlacement();
	updateSignPrepareAll();
	updateSignEncryption();
	el.signPanel.showModal();
});
el.signSeal.addEventListener("change", updateSignPlacement);
el.signPlacement.addEventListener("change", updateSignPlacement);
el.signEncryptionType.addEventListener("change", updateSignEncryption);
el.signCancel.addEventListener("click", () => state.signing ? cancelSigning() : el.signPanel.close());
el.signPanel.addEventListener("cancel", event => {
	if (state.signing) { event.preventDefault(); cancelSigning(); }
});
el.signPanel.addEventListener("close", () => {
	if (!el.signPanel.open && !sealPreview) {
		releaseFormFiles(el.signForm);
		el.signForm.reset();
		updateSignPlacement();
		updateSignPrepareAll();
		updateSignEncryption();
	}
});
el.signForm.addEventListener("submit", signDocument);
document.querySelector("#signPick").addEventListener("click", openSealPosition);
el.viewerPanel.addEventListener("pointerdown", pageView.hydrateTargetTextLayer, true);
el.viewerPanel.addEventListener("pointermove", pageView.hydrateTargetTextLayer, { capture: true, passive: true });
el.viewerPanel.addEventListener("dblclick", pageView.hydrateTargetTextLayer, true);
el.viewerPanel.addEventListener("pointerdown", beginSealDrag, true);
el.viewerPanel.addEventListener("pointerdown", pickResourceObject, true);
document.addEventListener("keydown", event => {
	if (!resourceManager.pick || el.objectPicker.open || el.confirmPanel.open) return;
	if (event.key === "Escape") { event.preventDefault(); event.stopImmediatePropagation(); finishResourcePick(); return; }
	if (event.target.closest?.("input, textarea, select")) return;
	if (event.key !== "Tab") { event.preventDefault(); event.stopImmediatePropagation(); }
}, true);
el.viewerPanel.addEventListener("pointermove", moveSealDrag, true);
el.viewerPanel.addEventListener("pointerup", confirmSealPosition, true);
el.viewerPanel.addEventListener("pointercancel", () => { if (sealPreview) finishSealPosition(); }, true);
el.verifyButton.addEventListener("click", async () => {
	const tab = documentTab();
	if (!state.doc || document.body.hasAttribute("data-busy")) return;
	if (hasPendingCanvasEdit() && !await commitPendingEdit(tab)) return;
	if (!isForegroundDocument(tab) || !state.doc || document.body.hasAttribute("data-busy")) return;
	el.verifyForm.inert = false;
	el.verifyForm.reset();
	el.verifyStatus.textContent = "";
	el.verifyPanel.showModal();
});
el.verifyCancel.addEventListener("click", () => el.verifyPanel.close());
el.verifyPanel.addEventListener("cancel", event => {
	if (el.verifyForm.inert) event.preventDefault();
});
el.verifyPanel.addEventListener("close", () => {
	if (!el.verifyPanel.open) {
		releaseFormFiles(el.verifyForm);
		el.verifyForm.reset();
	}
});
el.verifyForm.addEventListener("submit", verifyDocument);
el.credentialsCancel.addEventListener("click", () => finishCredentials(null));
el.credentialsPanel.addEventListener("cancel", event => { event.preventDefault(); finishCredentials(null); });
el.credentialsPanel.addEventListener("close", () => { if (!el.credentialsPanel.open) finishCredentials(null); });
el.credentialsType.addEventListener("change", updateCredentialsType);
el.credentialsForm.addEventListener("submit", async event => {
	event.preventDefault();
	if (!credentialRequest) return;
	if (el.credentialsType.value === "certificate") {
		const request = credentialRequest;
		let key;
		const keyPassword = new TextEncoder().encode(el.credentialsKeyPassword.value);
		el.credentialsKeyPassword.value = "";
		try {
			key = (await securityFiles(el.credentialsKey))[0];
			const certificate = (await securityFiles(el.credentialsCertificate))[0];
			if (credentialRequest !== request) { key?.fill(0); keyPassword.fill(0); return; }
			if (!key || !certificate) { el.credentialsStatus.textContent = "请选择证书和私钥"; key?.fill(0); keyPassword.fill(0); return; }
			finishCredentials({password:new Uint8Array(), key, keyPassword, certificate, userName:el.credentialsUser.value.trim()});
		} catch {
			key?.fill(0);
			keyPassword.fill(0);
			if (credentialRequest === request) el.credentialsStatus.textContent = "文件读取失败";
		}
		return;
	}
	if (!el.credentialsPassword.value) return;
	finishCredentials({ password: new TextEncoder().encode(el.credentialsPassword.value), userName: el.credentialsUser.value.trim() });
});
el.togglePagesButton.addEventListener("click", () => toggleSidebar("pages"));
el.toggleMetaButton.addEventListener("click", () => toggleSidebar("meta"));
el.pagesTab.addEventListener("click", () => showNavigation(el.pagesTab));
el.annotationsTab.addEventListener("click", () => showNavigation(el.annotationsTab));
el.annotationsList.addEventListener("scroll", () => {
	if (!el.annotationsPanel.hidden && annotationList.view === state.annotationSummary?.view) state.annotationFilter.top = el.annotationsList.scrollTop;
});
el.annotationsFilter.addEventListener("input", () => { state.annotationFilter.query = el.annotationsFilter.value; state.annotationFilter.top = 0; renderAnnotationSummary(); });
el.annotationsKind.addEventListener("change", () => { state.annotationFilter.kind = el.annotationsKind.value; state.annotationFilter.top = 0; renderAnnotationSummary(); });
el.versionExport.addEventListener("click", exportManagedVersion);
editorClick(settingsElements.Button, () => openDocumentSettings(), false, false);
editorClick(el.invoiceButton, () => openDocumentSettings(true), false, false);
settingsElements.Form.addEventListener("submit", event => event.preventDefault());
settingsElements.Panel.addEventListener("cancel", event => { event.preventDefault(); closeDocumentSettings(); });
settingsElements.Panel.addEventListener("close", () => { if (!settings.suspended) { settings.sequence++; settings.panelScope = ""; settings.drafts.clear(); settings.views.clear(); settings.view = ""; invoicePanel.drafts.clear(); invoicePanel.views.clear(); invoicePanel.key = ""; } });
document.querySelector("#objectActionsButton").addEventListener("click", async () => {
	const resolved = resolveEditorTarget(state.styleTarget);
	if (!resolved || resolved.stale) { el.objectStylePanel.close(); return; }
	const item = resolved.item;
	if (!item || item.scoped || item.items || item.type === "Annotation") return;
	const original = state.objectLinkOriginal;
	if ((el.objectLinkKind.value !== original.kind || el.objectLinkAddress.value !== original.address || el.objectLinkPage.value !== original.page)
		&& !await requestConfirmation("链接尚未应用，放弃链接更改？")) return;
	const current = resolveEditorTarget(state.styleTarget);
	if (!current || current.stale) { el.objectStylePanel.close(); return; }
	syncObjectLink(current.item);
	await openDocumentSettings(false, { locked: true, scope: "object", kind: "actions", page: current.item.index, object: current.item.id });
});
el.outlinesTab.addEventListener("click", () => showNavigation(el.outlinesTab));
el.searchTab.addEventListener("click", () => focusSearch());
el.navigationTabs.addEventListener("keydown", (event) => {
	if (event.isComposing || event.altKey || event.ctrlKey || event.metaKey || event.shiftKey) {
		return;
	}
	if (["ArrowLeft", "ArrowRight", "Home", "End"].includes(event.key)) {
		event.preventDefault();
		const tabs = [el.pagesTab, el.outlinesTab, el.annotationsTab, el.searchTab].filter((tab) => !tab.hidden);
		const current = tabs.indexOf(event.target);
		const index = event.key === "Home" ? 0 : event.key === "End" ? tabs.length - 1
			: (current + (event.key === "ArrowRight" ? 1 : -1) + tabs.length) % tabs.length;
		showNavigation(tabs[index]);
		tabs[index].focus({ preventScroll: true });
	}
});
el.searchForm.addEventListener("submit", (event) => {
	event.preventDefault();
	if (state.searchRunning) stopSearch();
	else searchDocument();
});
el.searchInput.addEventListener("input", () => resetSearch(false));
for (const [button, key] of [[el.searchCase, "caseSensitive"], [el.searchWord, "wholeWord"], [el.searchRegex, "regex"], [el.searchCrossLine, "crossLine"]]) {
	button.addEventListener("click", () => {
		state.searchOptions = { ...state.searchOptions, [key]: !state.searchOptions?.[key] };
		syncSearchOptionButtons();
		resetSearch(false);
		if (el.searchInput.value.length > 0) searchDocument();
	});
}
el.replaceOneButton.addEventListener("click", () => replaceCurrentSearchMatch());
el.replaceAllButton.addEventListener("click", () => replaceAllSearchMatches());
el.redactSearchButton.addEventListener("click", () => {
	const query = el.searchInput.value;
	if (!query.length || !state.editing || !state.ready || document.body.hasAttribute("data-busy") || el.redactSearchButton.disabled) return;
	openRedactPanel("search", { query, searchOptions: { ...(state.searchOptions || {}) } });
});
el.searchPrev.addEventListener("click", () => selectSearchMatch(Math.max(0, state.searchIndex) - 1));
el.searchNext.addEventListener("click", () => selectSearchMatch(state.searchIndex + 1));
el.searchPagePrev.addEventListener("click", () => changeSearchResultPage(-1));
el.searchPageNext.addEventListener("click", () => changeSearchResultPage(1));
document.addEventListener("selectstart", event => {
	const target = event.target instanceof Element ? event.target : event.target?.parentElement;
	if (target && !state.editing && !state.panMode && !sealPreview && target.closest(".page-surface")) return;
	const style = target && getComputedStyle(target);
	if (!style || (style.userSelect || style.webkitUserSelect) !== "text") event.preventDefault();
}, true);
document.addEventListener("contextmenu", event => {
	if (!event.defaultPrevented && !allowNativeContextMenu(event.target)) event.preventDefault();
});
document.addEventListener("keydown", handleKeyDown);
document.addEventListener("keydown", event => {
	if (event.key === "Tab") el.viewerPanel.classList.add("keyboard-focus");
}, true);
document.addEventListener("pointerdown", () => el.viewerPanel.classList.remove("keyboard-focus"), true);
el.fontAddButton.addEventListener("click", () => openFontFile(el.fontInput));
el.fontDirectoryButton.addEventListener("click", () => openFontFile(el.fontDirectoryInput));
el.localFontButton.addEventListener("click", loadLocalFonts);
el.embedAllFontsButton.addEventListener("click", () => processAllFonts(1));
el.externalizeAllFontsButton.addEventListener("click", () => processAllFonts(2));
el.ofdInput.addEventListener("change", async () => {
	const files = Array.from(el.ofdInput.files || []);
	el.ofdInput.value = "";
	await Promise.all(files.map(async file => {
		if (!await openOFD(file)) await releaseNative(file);
	}));
});
el.fontInput.addEventListener("change", openSelectedFonts);
el.fontDirectoryInput.addEventListener("change", openSelectedFonts);
let pendingViewAction = null;
async function runViewAction(action) {
	if (!state.doc || document.body.hasAttribute("data-busy")) return;
	const tab = documentTab();
	if (hasPendingCanvasEdit()) {
		if (pendingViewAction && pendingViewAction.tab === tab) {
			pendingViewAction.action = action;
			return pendingViewAction.promise;
		}
		const entry = { tab, action, promise: null };
		pendingViewAction = entry;
		entry.promise = (async () => {
			try {
				if (!await commitPendingEdit(tab)) return;
				if (!isForegroundDocument(tab) || !state.doc || document.body.hasAttribute("data-busy")) return;
				return await entry.action();
			} finally {
				if (pendingViewAction === entry) pendingViewAction = null;
			}
		})();
		return entry.promise;
	}
	if (!isForegroundDocument(tab) || !state.doc || document.body.hasAttribute("data-busy")) return;
	return action();
}
el.prevButton.addEventListener("click", () => runViewAction(() => pageView.renderPage(pageView.pageGroupStart() - state.pageLayout)));
el.imageDPI.addEventListener("change", () => changeDisplayMode());
el.renderVectorButton.addEventListener("click", () => changeDisplayMode("svg"));
el.renderRasterButton.addEventListener("click", () => changeDisplayMode("raster"));
el.nextButton.addEventListener("click", () => runViewAction(() => pageView.renderPage(pageView.pageGroupStart() + state.pageLayout)));
el.zoomOutButton.addEventListener("click", () => runViewAction(() => pageView.stepScale(-0.1)));
el.zoomInButton.addEventListener("click", () => runViewAction(() => pageView.stepScale(0.1)));
el.viewerPanel.addEventListener("wheel", event => {
	if (!event.ctrlKey && !event.metaKey) {
		pageView.flushScalePreview();
		return;
	}
	if (!state.doc || document.body.hasAttribute("data-busy") || formDialogOpen() || documentDialogs.applicationOpen() || canvasEditor.input) return;
	event.preventDefault();
	const step = Math.abs(event.deltaY) < 40 ? -event.deltaY * 0.005 : (event.deltaY < 0 ? 0.1 : -0.1);
	if (step) pageView.stepScale(step, { clientX: event.clientX, clientY: event.clientY });
}, { passive: false });
el.fitButton.addEventListener("click", () => runViewAction(() => pageView.fitWidth()));
el.fitHeightButton.addEventListener("click", () => runViewAction(() => pageView.fitHeight()));
el.rotateButton.addEventListener("click", () => runViewAction(() => pageView.rotatePages()));
el.panButton.addEventListener("click", async () => {
	const tab = documentTab();
	if (hasPendingCanvasEdit() && !await commitPendingEdit(tab)) return;
	if (isForegroundDocument(tab)) pageView.togglePan();
});
el.continuousButton.addEventListener("click", () => runViewAction(() => pageView.toggleContinuous()));
el.pageLayoutButton.addEventListener("click", () => runViewAction(() => pageView.togglePageLayout()));
for (const button of [el.prevButton, el.nextButton, el.continuousButton, el.pageLayoutButton, el.zoomOutButton, el.zoomInButton, el.fitButton, el.fitHeightButton, el.rotateButton]) {
	button.addEventListener("pointerdown", (event) => {
		if (canvasEditor.input || canvasEditor.nudge) event.preventDefault();
	});
}
el.annotationButton.addEventListener("click", toggleAnnotations);
document.addEventListener("copy", copySelection);
document.addEventListener("cut", copySelection);
document.addEventListener("paste", pasteEditorContent);
document.addEventListener("selectionchange", syncSelection);
el.exportFormat.addEventListener("change", updateExportControls);
el.outputCompression.addEventListener("change", updateCompressionControl);
el.exportButton.addEventListener("click", () => openExportPanel());
el.exportCancel.addEventListener("click", () => el.exportPanel.close());
el.encryptionPanel.addEventListener("close", () => { if (!el.encryptionPanel.open) clearEncryptionForm(); });
el.encryptionPanel.addEventListener("cancel", event => { if (el.encryptionForm.inert) event.preventDefault(); });
el.encryptionCancel.addEventListener("click", () => el.encryptionPanel.close());
el.encryptionType.addEventListener("change", () => {
	state.encryptionChanged = false;
	updateEncryptionType();
});
el.encryptionChange.addEventListener("click", () => {
	state.encryptionChanged = true;
	updateEncryptionType();
	(el.encryptionType.value === "password" ? el.encryptionPassword : el.encryptionCertificates).focus();
});
el.encryptionForm.addEventListener("submit", applyEncryption);
el.cancelExportButton.addEventListener("click", cancelExport);
el.exportAll.addEventListener("change", updateExportRange);
el.exportCurrent.addEventListener("change", updateExportRange);
el.exportSpecified.addEventListener("change", () => {
	updateExportRange();
	el.exportRange.focus();
});
el.exportRange.addEventListener("input", updateExportRange);
el.exportForm.addEventListener("submit", async (event) => {
	event.preventDefault();
	if (!el.exportSubmit.disabled) {
		if (el.exportCurrent.checked) return exportFile(false);
		return exportFile(true, state.exportPages);
	}
});
el.refreshAppButton.addEventListener("click", refreshApplication);
el.pageInput.addEventListener("focus", () => el.pageInput.select());
const restorePageInput = () => {
	el.pageInput.value = state.doc ? String(state.pageIndex + 1) : "1";
};
el.pageInput.addEventListener("change", async () => {
	const raw = el.pageInput.value.trim();
	const page = /^\d+$/.test(raw) ? Number.parseInt(raw, 10) : NaN;
	if (!state.doc || !Number.isFinite(page) || page < 1 || page > state.doc.pageCount || document.body.hasAttribute("data-busy")) {
		restorePageInput();
		return;
	}
	const tab = documentTab();
	const result = await runViewAction(() => pageView.renderPage(page - 1));
	if (isForegroundDocument(tab) && !result) restorePageInput();
});
el.pageInput.addEventListener("blur", () => {
	if (!state.doc) return;
	const raw = el.pageInput.value.trim();
	const page = /^\d+$/.test(raw) ? Number.parseInt(raw, 10) : NaN;
	if (!Number.isFinite(page) || page < 1 || page > state.doc.pageCount || page !== state.pageIndex + 1) restorePageInput();
});
window.addEventListener("resize", scheduleResizeViewer);
window.addEventListener("resize", () => {
	for (const tabs of document.querySelectorAll(".panel-tabs, .document-tabs")) revealPanelTab(tabs);
	updateTitleBarIcons();
});
el.documentTabs.addEventListener("scroll", updateTitleBarIcons);
window.addEventListener("blur", () => pageView.endPan());
COMPACT_LAYOUT.addEventListener("change", syncLayoutMode);
el.viewerPanel.addEventListener("scroll", () => {
	if (pageView.isZoomPreviewScrollNoise()) return;
	pageView.flushScalePreview();
	pageView.schedulePageSync();
});
el.navigationContent.addEventListener("scroll", () => {
	if (pageView.consumeProgrammaticThumbScroll()) return;
	if (state.thumbnailFrame) return;
	state.thumbnailFrame = requestAnimationFrame(() => {
		state.thumbnailFrame = 0;
		pageView.syncThumbnailWindow(true);
	});
});
new ResizeObserver(() => {
	pageView.invalidateViewportMetrics(state.thumbnailWindow);
	if (!state.doc || el.pageList.hidden || !state.showPages || state.thumbnailFrame) return;
	state.thumbnailFrame = requestAnimationFrame(() => {
		state.thumbnailFrame = 0;
		pageView.syncThumbnailWindow();
	});
}).observe(el.navigationContent);
for (const [viewport, current] of [[el.viewerPanel, () => state.pageWindow], [el.navigationContent, () => el.pageList.hidden ? null : state.thumbnailWindow]]) {
	viewport.addEventListener("pointerdown", event => {
		const view = current();
		if (!view) return;
		const rect = viewport.getBoundingClientRect();
		if (event.clientX < rect.left + viewport.clientLeft || event.clientX >= rect.left + viewport.clientLeft + viewport.clientWidth
			|| event.clientY < rect.top + viewport.clientTop || event.clientY >= rect.top + viewport.clientTop + viewport.clientHeight) {
			pageView.resetRelativeScroll(view);
			return;
		}
		view.relativeScroll = event.pointerType === "touch" || state.editing && !!event.target.closest(".page-shell");
	});
	const resetRelative = event => {
		pageView.releaseRelativeScrollPointer(current(), event);
	};
	window.addEventListener("pointerup", resetRelative);
	window.addEventListener("pointercancel", resetRelative);
	viewport.addEventListener("lostpointercapture", resetRelative);
}
el.viewerPanel.addEventListener("pointerdown", pageView.startPan);
el.viewerPanel.addEventListener("pointerdown", event => {
	if (state.editing && canvasEditor.drag?.tip && canvasEditor.drag?.item?.surface) {
		pageView.syncSurfaceOverlayScale(canvasEditor.drag.item.surface);
	}
	if (event.button !== 0 || state.editing || document.body.hasAttribute("data-busy")) return;
	const shell = event.target.closest(".page-shell");
	if (shell && state.doc) pageView.setCurrentPage(Number(shell.dataset.pageIndex));
});
el.viewerPanel.addEventListener("pointermove", pageView.movePan);
el.viewerPanel.addEventListener("pointerup", pageView.endPan);
el.viewerPanel.addEventListener("pointercancel", pageView.endPan);
el.viewerPanel.addEventListener("lostpointercapture", pageView.endPan);
el.viewerPanel.addEventListener("click", () => {
	if (COMPACT_LAYOUT.matches && (state.showPages || state.showMeta)) {
		state.showPages = false;
		state.showMeta = false;
		updateSidebarState();
	}
});
el.viewerPanel.addEventListener("dblclick", openOFDFromViewer);
document.addEventListener("dragover", (event) => {
	if (event.dataTransfer.types.includes("Files")) {
		event.preventDefault();
		const allowBatch = batchElements.Panel.open && (nativeHost || batchElements.Panel.contains(event.target)) && !batch.running && !documentDialogs.applicationOpen();
		event.dataTransfer.dropEffect = workspace.closing || !allowBatch && (document.body.hasAttribute("data-busy") || formDialogOpen() || documentDialogs.applicationOpen()) ? "none" : "copy";
	}
});
document.addEventListener("drop", openOFDFromDrop);
el.fontList.addEventListener("focusout", () => {
	if (state.fontSyncPending) {
		window.setTimeout(syncUserFonts, 0);
	}
});
document.addEventListener("visibilitychange", () => {
	if (!document.hidden) {
		scheduleFontSync();
	}
});

el.fontDirectoryButton.disabled = !("webkitdirectory" in el.fontDirectoryInput);
nativeHost?.installFileInputs(error => showError(error, false));
if (nativeHost) document.title = "OFDGo - OFD编辑器";
documentTab();
renderDocumentTabs();
el.documentNewTab.addEventListener("click", openEmptyDocumentTab);
updateSidebarState();
boot();

function editableTextControl(target) {
	const element = target instanceof Element ? target : target?.parentElement;
	const field = element?.closest?.('input, textarea, [contenteditable]:not([contenteditable="false"])');
	return !!field && !field.matches('input:is([type="checkbox"], [type="radio"], [type="button"], [type="submit"], [type="reset"], [type="color"], [type="range"], [type="file"])');
}

function allowNativeContextMenu(target) {
	if (editableTextControl(target)) return true;
	const element = target instanceof Element ? target : target?.parentElement;
	if (!element) return false;
	const selection = document.getSelection();
	if (!selection || selection.isCollapsed) return false;
	return !state.editing && !!element.closest(".page-surface") || !!element.closest(".meta-list, .panel-detail, .annotation-detail, .structure-xml");
}

function editorShortcutTarget(target) {
	const field = target.closest?.("input, textarea, select, [contenteditable]");
	return !field || el.editorTools.contains(field) && field.matches('select, input[type="checkbox"], input[type="radio"], input[type="color"], input[type="range"]');
}

function handleKeyDown(event) {
	if (sealPreview && !el.confirmPanel.open) {
		if (event.key === "Escape") { event.preventDefault(); finishSealPosition(); }
		return;
	}
	if (event.defaultPrevented || event.isComposing || event.altKey) {
		return;
	}
	const key = event.key;
	const target = event.target;
	if ((event.ctrlKey || event.metaKey) && !event.shiftKey && key.toLowerCase() === "p") {
		event.preventDefault();
		openPrintPanel();
		return;
	}
	if (nativeHost && (event.ctrlKey || event.metaKey) && (key === "Tab" || key.toLowerCase() === "w")) {
		event.preventDefault();
		if (document.body.hasAttribute("data-busy") || documentDialogs.applicationOpen() || formDialogOpen() && !documentTab().print?.context && !batchElements.Panel.open) return;
		if (key.toLowerCase() === "w") closeTab(documentTab());
		else {
			const count = workspace.tabs.length, index = workspace.tabs.indexOf(documentTab());
			activateDocumentTab(workspace.tabs[(index + (event.shiftKey ? -1 : 1) + count) % count]);
		}
		return;
	}
	if ((event.ctrlKey || event.metaKey) && key.toLowerCase() === "s" && state.doc
		&& (state.editorInfo || state.ofdBytes)) {
		event.preventDefault();
		if (!document.body.hasAttribute("data-busy") && !formDialogOpen()) exportFile(true, null, "ofd", event.shiftKey);
		return;
	}
	if ((event.ctrlKey || event.metaKey) && !event.shiftKey && key.toLowerCase() === "a") {
		if (editableTextControl(target)) return;
		event.preventDefault();
		if (state.doc && !document.body.hasAttribute("data-busy") && !formDialogOpen()) {
			if (state.editing) canvasEditor.selectAll(state.pageIndex);
			else selectDocumentText();
		}
		return;
	}
	if (document.body.hasAttribute("data-busy") || formDialogOpen()) {
		return;
	}
	if (state.pageWindow && (!event.shiftKey || key === " ") && el.viewerPanel.contains(target)
		&& !target.closest("input, textarea, select, button, a, [contenteditable]")) {
		const view = state.pageWindow;
		const delta = { ArrowUp: -40, ArrowDown: 40, PageUp: -el.viewerPanel.clientHeight * 0.9, PageDown: el.viewerPanel.clientHeight * 0.9,
			" ": el.viewerPanel.clientHeight * 0.9 * (event.shiftKey ? -1 : 1) }[key];
		if (!event.ctrlKey && !event.metaKey && (delta !== undefined || key === "Home" || key === "End" || key === "ArrowLeft" || key === "ArrowRight")) {
			pageView.flushScalePreview();
		}
		if (key === "Home" || key === "End") {
			event.preventDefault();
			view.relativeScroll = false;
			pageView.syncPageWindow(view, key === "Home" ? -pageView.windowInset(view) : view.total);
			pageView.syncCurrentPageFromScroll();
			return;
		}
		if (delta !== undefined && !event.ctrlKey && !event.metaKey && view.total > SCROLL_SEGMENT_SIZE) {
			event.preventDefault();
			pageView.scrollPageWindowBy(view, delta);
			return;
		}
	}
	if (event.ctrlKey || event.metaKey) {
		if (state.editing && editorShortcutTarget(target)
			&& (key.toLowerCase() === "z" || (!event.shiftKey && key.toLowerCase() === "y"))) {
			event.preventDefault();
			(key.toLowerCase() === "y" || event.shiftKey ? el.redoButton : el.undoButton).click();
		} else if (!event.shiftKey && key.toLowerCase() === "o") {
			event.preventDefault();
			openOFDFile();
		} else if (!event.shiftKey && key.toLowerCase() === "f" && state.doc) {
			event.preventDefault();
			focusSearch();
		}
		return;
	}
	if (!state.doc) {
		return;
	}
	if (state.editing && !event.shiftKey && editorShortcutTarget(target)
		&& (el.editorTools.contains(target) && (key === "Delete" || key === "Backspace" || key === "F2")
			|| !el.viewerPanel.contains(target) && (key === "Delete" || key === "Backspace"))) {
		canvasEditor.keyDown(event, true);
		return;
	}
	if (key === "Escape" && !event.shiftKey && state.documentSelection && el.viewerPanel.contains(target)
		&& !target.closest("input, textarea, select, [contenteditable]")) {
		event.preventDefault();
		document.getSelection().removeAllRanges();
		syncSelection();
		return;
	}
	if (key === "F3") {
		event.preventDefault();
		focusSearch(event.shiftKey ? -1 : 1);
		return;
	}
	if (key === "Escape" && !event.shiftKey && !el.searchPanel.hidden && (el.pageListPanel.contains(target) || el.viewerPanel.contains(target))) {
		event.preventDefault();
		resetSearch();
		showNavigation(el.pagesTab);
		if (COMPACT_LAYOUT.matches && state.showPages) {
			state.showPages = false;
			updateSidebarState();
		}
		canvasEditor.focus();
		return;
	}
	if (key === "Enter" && target === el.pageInput && !event.shiftKey) {
		event.preventDefault();
		if (!event.repeat) el.pageInput.dispatchEvent(new Event("change"));
		return;
	}
	if (key === "Enter" && target === el.searchInput && event.shiftKey && state.searchMatches.length) {
		event.preventDefault();
		selectSearchMatch(Math.max(0, state.searchIndex) - 1);
		return;
	}
	if (!el.viewerPanel.contains(target) || target.closest("input, textarea, select, button, a, [contenteditable]")) {
		return;
	}
	let button;
	if (key === "+" || (key === "=" && !event.shiftKey)) {
		button = el.zoomInButton;
	} else if (key === "-" && !event.shiftKey) {
		button = el.zoomOutButton;
	} else if (!event.shiftKey && (key === "ArrowLeft" || key === "ArrowRight")) {
		if (document.getSelection().isCollapsed && el.viewerPanel.scrollWidth <= el.viewerPanel.clientWidth) {
			button = key === "ArrowLeft" ? el.prevButton : el.nextButton;
		}
	}
	if (button) {
		event.preventDefault();
		button.click();
	}
}

function formDialogOpen() {
	if (documentTab().print?.context) return true;
	return el.confirmPanel.open || el.appearancePanel.open || Boolean(sealPreview || resourceManager.pick) || el.aboutPanel.open || el.closePanel.open || el.attachmentDialog.open || settingsElements.Panel.open || fontBindingElements.Panel.open || el.signPanel.open || el.verifyPanel.open || el.credentialsPanel.open || el.encryptionPanel.open || batchElements.Panel.open || el.exportPanel.open || el.createPanel.open || el.insertPanel.open || el.pagePanel.open || el.paragraphPanel.open || el.importPanel.open || el.infoPanel.open || el.documentPanel.open
		|| resourceElements.Panel.open || el.structureDialog.open || el.versionPanel.open || el.batchPagesPanel.open || el.objectStylePanel.open || el.outlinePanel.open || el.objectBoundsPanel.open || el.annotationNote.open || el.annotationCreate.open || el.objectPicker.open || el.redactPanel.open || el.stampLibraryPanel.open || tableController.isDialogOpen();
}

async function openAboutPanel() {
	el.aboutVersion.textContent = "读取中";
	documentDialogs.showApplication(el.aboutPanel);
	let raw = "";
	try {
		const response = await fetch("./", { cache: "no-store" });
		if (response.ok) raw = response.headers.get("X-OFDGo-Build-Version") || "";
	} catch {
		if (el.aboutPanel.open) el.aboutVersion.textContent = "版本信息不可用";
		return;
	}
	if (!el.aboutPanel.open) return;
	const value = raw.trim();
	if (!value || value.toLowerCase() === "develop") {
		el.aboutVersion.textContent = "develop";
		return;
	}
	if (/^[vV]?(?:0|[1-9]\d*)\.(?:0|[1-9]\d*)(?:\.(?:0|[1-9]\d*))?(?:-(?:0|[1-9]\d*|\d*[A-Za-z-][0-9A-Za-z-]*)(?:\.(?:0|[1-9]\d*|\d*[A-Za-z-][0-9A-Za-z-]*))*)?(?:\+[0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*)?$/.test(value)) {
		el.aboutVersion.textContent = value;
		return;
	}
	const match = /^(\d+)-([0-9a-f]{40}|[0-9a-f]{64})$/i.exec(value);
	const seconds = Number(match?.[1]);
	const date = new Date(seconds * 1000);
	if (!match || !Number.isSafeInteger(seconds) || seconds <= 0 || Number.isNaN(date.getTime())) {
		el.aboutVersion.textContent = "版本信息异常";
		return;
	}
	const day = date.toLocaleDateString("zh-CN", { timeZone: "Asia/Shanghai", year: "numeric", month: "2-digit", day: "2-digit" }).replaceAll("/", "");
	el.aboutVersion.textContent = `${day}-${match[2].slice(0, 7)}`;
}

const appearanceStatus = new Map();

function activeAppearanceCategory() {
	return el.appearancePanel.querySelector('[data-appearance-category][data-selected="true"]')?.dataset.appearanceCategory || "theme";
}

function renderAppearanceStatus() {
	const entry = appearanceStatus.get(activeAppearanceCategory());
	el.appearanceStatus.textContent = entry?.text || "";
	el.appearanceSpinner.hidden = !entry?.busy;
}

function setAppearanceStatus(text = "", busy = false, category = activeAppearanceCategory(), persistent = false) {
	if (text) appearanceStatus.set(category, { text, busy, persistent });
	else appearanceStatus.delete(category);
	if (category === activeAppearanceCategory()) renderAppearanceStatus();
}

function clearAppearanceIdleStatus() {
	for (const [category, entry] of appearanceStatus) if (!entry.busy) appearanceStatus.delete(category);
	renderAppearanceStatus();
}

function reportAppearanceError(error, category = activeAppearanceCategory()) {
	if (el.appearancePanel.open) setAppearanceStatus(String(error?.message || error), false, category);
	else showError(error, false);
}

function virtualPrinterStatusError(status = virtualPrinterState) {
	return [status?.error, status?.system?.error].filter(Boolean).join("；");
}

function setVirtualPrinterStatus(message = "", status = virtualPrinterState) {
	const fallback = virtualPrinterStatusError(status);
	setAppearanceStatus(message || fallback, false, "printer", !message && Boolean(fallback));
}

function restoreAppearanceStatus(category) {
	const entry = appearanceStatus.get(category);
	if (!entry || entry.busy || entry.persistent) return;
	const fallback = category === "printer" ? virtualPrinterStatusError() : "";
	setAppearanceStatus(fallback, false, category, Boolean(fallback));
}

function selectAppearanceCategory(value) {
	const previous = activeAppearanceCategory();
	if (previous !== value) restoreAppearanceStatus(previous);
	for (const button of el.appearancePanel.querySelectorAll("[data-appearance-category]")) button.dataset.selected = String(button.dataset.appearanceCategory === value);
	for (const section of el.appearancePanel.querySelectorAll("[data-appearance-page]")) section.hidden = section.dataset.appearancePage !== value;
	el.appearancePanel.querySelector(".appearance-content").scrollTop = 0;
	renderAppearanceStatus();
}

async function refreshFileAssociations(keepMessage = false) {
	if (!nativeHost || el.associationSection.dataset.busy) return;
	el.associationSection.dataset.busy = "true";
	for (const control of el.associationSection.querySelectorAll("button")) control.disabled = true;
	for (const label of el.associationSection.querySelectorAll(".association-state")) label.textContent = "查询中";
	try {
		const states = await nativeHost.call("association.query", {});
		el.associationCategory.hidden = !states.user.supported;
		if (el.associationCategory.hidden && el.associationCategory.dataset.selected === "true") {
			selectAppearanceCategory("theme");
			if (el.appearancePanel.open) el.appearancePanel.querySelector('[data-appearance-category="theme"]').focus({preventScroll:true});
		}
		const errors = [];
		for (const row of el.associationSection.querySelectorAll(".association-row")) {
			const state = states[row.dataset.scope];
			const label = row.querySelector(".association-state");
			label.textContent = state.error || !state.writable ? "不可用" : state.complete ? "已注册" : state.registered ? "待更新" : "未注册";
			if (state.error) errors.push(`${row.firstElementChild.textContent}：${state.error}`);
			row.querySelector('[data-action="register"]').disabled = !state.writable || !!state.error || state.complete;
			row.querySelector('[data-action="remove"]').disabled = !state.writable || !!state.error || !state.registered;
		}
		if (!keepMessage) setAppearanceStatus(errors.join("；"), false, "association", true);
	} catch (error) {
		el.associationCategory.hidden = false;
		for (const label of el.associationSection.querySelectorAll(".association-state")) label.textContent = "不可用";
		setAppearanceStatus(`查询失败：${error.message}`, false, "association", true);
	} finally {
		delete el.associationSection.dataset.busy;
	}
}

async function changeFileAssociation(event) {
	const button = event.target.closest("button[data-action]");
	if (!nativeHost || !button || button.disabled || el.associationSection.dataset.busy) return;
	const row = button.closest(".association-row");
	const verb = button.dataset.action === "register" ? "注册" : "撤销";
	let failed = false;
	el.associationSection.dataset.busy = "true";
	for (const control of el.associationSection.querySelectorAll("button")) control.disabled = true;
	row.querySelector(".association-state").textContent = `${verb}中`;
	setAppearanceStatus(`正在${verb}文件关联`, true, "association");
	try {
		await nativeHost.call(`association.${button.dataset.action}`, {scope:row.dataset.scope});
	} catch (error) {
		failed = true;
		setAppearanceStatus(`${row.firstElementChild.textContent}：${error.message}`, false, "association");
	} finally {
		delete el.associationSection.dataset.busy;
		await refreshFileAssociations(failed);
	}
}

let virtualPrinterState = null;

function parseVirtualPrinterAddr(addr) {
	const raw = (addr || "").trim();
	const parsePort = text => {
		if (!/^\d+$/.test(text)) return "";
		const parsed = Number(text);
		return Number.isInteger(parsed) && parsed >= 1 && parsed <= 65535 ? String(parsed) : "";
	};
	if (raw.startsWith("[")) {
		const end = raw.indexOf("]");
		if (end < 1 || raw[end + 1] !== ":") return { host: "", port: "8631", valid: false };
		const port = parsePort(raw.slice(end + 2));
		if (!port) return { host: "", port: "8631", valid: false };
		return { host: raw.slice(1, end).toLowerCase(), port, valid: true };
	}
	const first = raw.indexOf(":");
	const last = raw.lastIndexOf(":");
	if (first >= 0 && first === last) {
		const port = parsePort(raw.slice(first + 1));
		if (!port) return { host: "", port: "8631", valid: false };
		return { host: raw.slice(0, first).toLowerCase(), port, valid: true };
	}
	return { host: "", port: "8631", valid: false };
}

function syncVirtualPrinterPresetButtons(addr = el.printerListenAddr.value) {
	const { host, valid } = parseVirtualPrinterAddr(addr);
	el.printerLocalButton.dataset.pressed = String(valid && (host === "127.0.0.1" || host === "localhost" || host === "::1"));
	el.printerAllButton.dataset.pressed = String(valid && (host === "" || host === "::" || host === "0.0.0.0"));
}

function renderVirtualPrinter(status, message = "") {
	if (!status) {
		setAppearanceStatus(message, false, "printer");
		return;
	}
	virtualPrinterState = status;
	const check = (name, value) => {
		const input = el.printerSection.querySelector(`input[name="${name}"][value="${value}"]`);
		if (input) input.checked = true;
	};
	const external = Boolean(status.external);
	el.printerNotice.textContent = external ? "已有打印服务运行，当前设置仅供查看" : "虚拟打印机仅在程序运行时可用";
	const saveDirectory = status.saveDirectory || "";
	const saveMode = status.saveMode === "silent" && saveDirectory ? "silent" : "prompt";
	check("printerEnabled", status.running ? "true" : "false");
	check("printerOutputMode", saveMode);
	const listenAddress = status.listenAddress || "127.0.0.1:8631";
	el.printerListenAddr.value = listenAddress;
	syncVirtualPrinterPresetButtons(listenAddress);
	el.printerOutputState.dataset.directory = saveDirectory;
	el.printerOutputState.textContent = saveMode === "silent" ? saveDirectory : "另存为";
	el.printerState.textContent = status.error ? "不可用" : status.running ? "运行中" : "未启用";
	const system = status.system || {};
	el.printerSystemRow.hidden = !system.supported;
	el.printerSystemState.textContent = system.error || !system.available ? "不可用" : system.complete ? "已添加" : system.installed ? "待更新" : "未添加";
	syncVirtualPrinterControls();
	setVirtualPrinterStatus(message, status);
}

function readVirtualPrinterControls() {
	const saveMode = el.printerSection.querySelector('input[name="printerOutputMode"]:checked')?.value === "silent" ? "silent" : "prompt";
	return {
		enabled: el.printerSection.querySelector('input[name="printerEnabled"]:checked')?.value === "true",
		saveMode,
		saveDirectory: saveMode === "silent" ? (el.printerOutputState.dataset.directory || "").trim() : "",
		listenAddress: el.printerListenAddr.value.trim() || "127.0.0.1:8631",
	};
}

function sameVirtualPrinterConfig(a, b) {
	return Boolean(a && b)
		&& Boolean(a.running) === Boolean(b.enabled)
		&& (a.saveMode || "prompt") === (b.saveMode || "prompt")
		&& (a.saveDirectory || "") === (b.saveDirectory || "")
		&& (a.listenAddress || "") === (b.listenAddress || "");
}

function syncVirtualPrinterControls() {
	const busy = Boolean(el.printerSection.dataset.busy);
	const locked = busy || Boolean(virtualPrinterState?.external);
	for (const input of el.printerSection.querySelectorAll('input[name="printerEnabled"], input[name="printerOutputMode"]')) input.disabled = locked;
	el.printerListenAddr.disabled = locked;
	el.printerLocalButton.disabled = locked;
	el.printerAllButton.disabled = locked;
	const isSilent = el.printerSection.querySelector('input[name="printerOutputMode"]:checked')?.value === "silent" && Boolean(el.printerOutputState.dataset.directory);
	el.printerOutputState.disabled = locked || !isSilent;
	const system = virtualPrinterState?.system;
	el.printerInstallButton.textContent = system?.installed && !system?.complete ? "更新" : "添加";
	el.printerInstallButton.disabled = busy || !virtualPrinterState?.running || !system?.available || Boolean(system?.error) || Boolean(system?.complete);
	el.printerUninstallButton.disabled = busy || !system?.available || Boolean(system?.error) || !system?.installed;
}

function setVirtualPrinterBusy(busy) {
	if (busy) el.printerSection.dataset.busy = "true";
	else delete el.printerSection.dataset.busy;
	for (const control of el.printerSection.querySelectorAll("input, button")) control.disabled = busy;
	if (!busy) syncVirtualPrinterControls();
}

async function refreshVirtualPrinter() {
	if (!nativeHost || el.printerSection.dataset.busy) return;
	setVirtualPrinterBusy(true);
	el.printerState.textContent = "查询中";
	if (!el.printerSystemRow.hidden) el.printerSystemState.textContent = "查询中";
	if (!virtualPrinterState) setAppearanceStatus("正在查询打印状态", true, "printer");
	try {
		renderVirtualPrinter(await nativeHost.call("printer.query", {}));
	} catch (error) {
		el.printerState.textContent = "不可用";
		el.printerSystemState.textContent = "不可用";
		setAppearanceStatus(`查询失败：${error.message}`, false, "printer", true);
	} finally {
		setVirtualPrinterBusy(false);
	}
}

async function applyVirtualPrinterSettings(next = readVirtualPrinterControls()) {
	if (!nativeHost || el.printerSection.dataset.busy || virtualPrinterState?.external) return;
	if (sameVirtualPrinterConfig(virtualPrinterState, next)) {
		setVirtualPrinterStatus();
		return;
	}
	setVirtualPrinterBusy(true);
	try {
		renderVirtualPrinter(await nativeHost.call("printer.update", next));
	} catch (error) {
		renderVirtualPrinter(virtualPrinterState, error.message);
	} finally {
		setVirtualPrinterBusy(false);
	}
}

function fillVirtualPrinterHost(host) {
	const { port } = parseVirtualPrinterAddr(el.printerListenAddr.value);
	el.printerListenAddr.value = host.includes(":") ? `[${host}]:${port}` : `${host}:${port}`;
	syncVirtualPrinterPresetButtons();
	void applyVirtualPrinterSettings();
}

async function pickVirtualPrinterDirectory() {
	if (!nativeHost || el.printerSection.dataset.busy || virtualPrinterState?.external) return;
	setVirtualPrinterBusy(true);
	let picked = "";
	try {
		picked = await nativeHost.call("printer.directory", {});
	} catch (error) {
		renderVirtualPrinter(virtualPrinterState, error.message);
		return;
	} finally {
		setVirtualPrinterBusy(false);
	}
	if (!picked) {
		renderVirtualPrinter(virtualPrinterState);
		return;
	}
	el.printerOutputState.dataset.directory = picked;
	el.printerOutputState.textContent = picked;
	el.printerSection.querySelector('input[name="printerOutputMode"][value="silent"]').checked = true;
	syncVirtualPrinterControls();
	await applyVirtualPrinterSettings();
}

function handleVirtualPrinterChange(event) {
	if (event.target?.name === "printerOutputMode") {
		if (event.target.value === "silent") {
			void pickVirtualPrinterDirectory();
			return;
		}
		el.printerOutputState.dataset.directory = "";
		el.printerOutputState.textContent = "另存为";
		syncVirtualPrinterControls();
	}
	void applyVirtualPrinterSettings();
}

async function changeSystemPrinter(action) {
	if (!nativeHost || el.printerSection.dataset.busy) return;
	setVirtualPrinterBusy(true);
	const isUpdate = action === "install" && Boolean(virtualPrinterState?.system?.installed && !virtualPrinterState?.system?.complete);
	const verb = action === "install" ? (isUpdate ? "更新" : "添加") : "移除";
	el.printerSystemState.textContent = `${verb}中`;
	setAppearanceStatus(`正在${verb}系统打印机`, true, "printer");
	try {
		renderVirtualPrinter(await nativeHost.call(`printer.${action}`, {}));
	} catch (error) {
		renderVirtualPrinter(virtualPrinterState, error.message);
	} finally {
		setVirtualPrinterBusy(false);
	}
}

function setObjectDimension(input, value) {
	input.value = String(Number(value.toFixed(2)));
	input.defaultValue = input.value;
	input.dataset.precise = String(value);
}

function objectDimension(input) {
	return Number(input.value === input.defaultValue ? input.dataset.precise : input.value);
}

function snapshotEditorItem(item) {
	return {
		index: item.index,
		id: item.id,
		type: item.type,
		order: item.order,
		scoped: Boolean(item.scoped),
		container: item.container,
		parent: item.parent,
		richText: Boolean(item.richText),
		capabilities: item.capabilities ? structuredClone(item.capabilities) : null,
		shape: item.shape,
		geometry: item.geometry ? { ...item.geometry } : null,
		oriented: item.oriented ? { ...item.oriented, box: { ...item.oriented.box }, matrix: [...item.oriented.matrix] } : null,
		paintSize: item.paintSize ? [...item.paintSize] : null,
		link: item.link,
		linkCount: item.linkCount,
		annotationType: item.annotationType,
	};
}

function snapshotEditorTarget(selected = canvasEditor.selected, members = canvasEditor.items()) {
	if (!selected || !members.length) return null;
	const items = members.map(snapshotEditorItem);
	const item = items.length === 1 ? items[0] : { index: selected.index, id: items.map(member => member.id), items };
	return { scope: documentPanelScope(state), index: item.index, ids: items.map(member => member.id), item, items };
}

function resolveEditorTarget(target) {
	if (!target) return null;
	if (target.scope !== documentPanelScope(state)) return { stale: true };
	const current = canvasEditor.selected, currentItems = canvasEditor.items();
	if (current && current.index === target.index && currentItems.length === target.ids.length
		&& target.ids.every(id => currentItems.some(member => member.id === id))) {
		return { item: current, items: currentItems };
	}
	const mounted = target.ids.map(id => canvasEditor.pageItem(target.index, id)).filter(Boolean);
	if (mounted.length === target.ids.length) {
		const item = mounted.length === 1 ? mounted[0] : { index: target.index, id: mounted.map(member => member.id), items: mounted };
		return { item, items: mounted };
	}
	return { item: target.item, items: target.items };
}

async function openObjectBounds() {
	const currentItem = canvasEditor.selected;
	if (currentItem) {
		const members = currentItem.items || [currentItem];
		if (members.some(member => member?.lite)) {
			const tab = documentTab(), openSeq = tab.state.openSeq;
			await ensureObjectDetails(tab, currentItem.index, members, { priority: 0 });
			if (!isForegroundDocument(tab) || openSeq !== tab.state.openSeq || canvasEditor.selected !== currentItem) return;
		}
	}
	const target = snapshotEditorTarget();
	if (!target) return;
	const item = canvasEditor.selected;
	let box = item.geometry || selectionBounds((item.items || [item]).map(member => member.bounds || member));
	if (item.geometry && lineShape(item.shape)) {
		box = { x: Math.min(box.x, box.x + box.width), y: Math.min(box.y, box.y + box.height), width: Math.abs(box.width), height: Math.abs(box.height) };
	}
	if (item.oriented) {
		const frame = item.oriented, [a, b, c, d, e, f] = frame.matrix;
		box = { x: a * frame.box.x + c * frame.box.y + e, y: b * frame.box.x + d * frame.box.y + f,
			width: frame.box.width * Math.hypot(a, b), height: frame.box.height * Math.hypot(c, d) };
	}
	const members = item.items || [item];
	const rotatable = !members.some(member => member.type === "Signature") && canEditObject(item, members.some(member => member.scoped) ? "transform" : "arrange");
	const baseAngle = item.items ? 0 : item.angle || 0;
	state.boundsTarget = target;
	state.boundsOriginal = { x: box.x, y: box.y, width: Math.abs(box.width), height: Math.abs(box.height), angle: baseAngle };
	for (const [input, key] of [[el.objectX,"x"], [el.objectY,"y"], [el.objectWidth,"width"], [el.objectHeight,"height"]]) setObjectDimension(input, state.boundsOriginal[key]);
	el.objectAngle.value = String(baseAngle);
	el.objectSkewX.value = "0";
	el.objectSkewY.value = "0";
	el.objectAngle.disabled = el.objectSkewX.disabled = el.objectSkewY.disabled = !rotatable;
	const degenerate = !(state.boundsOriginal.width > 1e-6 && state.boundsOriginal.height > 1e-6);
	el.objectAspect.checked = !degenerate;
	el.objectAspect.disabled = degenerate || !item.shape && !item.oriented && !canEditObject(item, "stretch") || lineShape(item.shape) && (!box.width || !box.height);
	el.objectWidth.disabled = lineShape(item.shape) && !box.width;
	el.objectHeight.disabled = lineShape(item.shape) && !box.height;
	el.objectBoundsStatus.textContent = "";
	el.objectBoundsPanel.showModal();
}

function canCopyStyle(item) {
	if (item?.type === "Annotation" || item?.richText) return false;
	if (!item?.scoped) return canEditObject(item, "update");
	if (item.type === "TextObject") return canEditObject(item, "replaceFont") && canEditObject(item, "paint");
	if (item.type === "PathObject") return canEditObject(item, "transform") && canEditObject(item, "paint");
	return item.type === "ImageObject" && canEditObject(item, "transform");
}

function syncObjectLink(item) {
	const link = item.link ? JSON.parse(item.link) : null;
	const targetPage = link?.Goto?.Dest ? pageIndexByID(state.doc.pages, link.Goto.Dest.PageID) : -1;
	el.objectLinkKind.value = item.linkCount > 1 ? "keep" : link?.URI ? "uri" : targetPage >= 0 ? "page" : link ? "keep" : "none";
	el.objectLinkKind.disabled = item.linkCount > 1;
	el.objectLinkAddress.value = link?.URI?.URI || "";
	el.objectLinkPage.value = String(targetPage >= 0 ? targetPage + 1 : 1);
	el.objectLinkPage.max = String(state.doc?.pages.length || 1);
	state.objectLinkOriginal = {kind: el.objectLinkKind.value, address: el.objectLinkAddress.value, page: el.objectLinkPage.value, link};
	updateObjectLinkFields();
}

async function openObjectStyle() {
	const currentItem = canvasEditor.selected;
	if (currentItem) {
		const members = currentItem.items || [currentItem];
		if (members.some(member => member?.lite)) {
			const tab = documentTab(), openSeq = tab.state.openSeq;
			await ensureObjectDetails(tab, currentItem.index, members, { priority: 0 });
			if (!isForegroundDocument(tab) || openSeq !== tab.state.openSeq || canvasEditor.selected !== currentItem) return;
		}
	}
	const target = snapshotEditorTarget();
	if (!target) return;
	const items = canvasEditor.items();
	state.styleTarget = target;
	const ordered = [...items].sort((a, b) => a.position - b.position);
	el.groupObjectsButton.disabled = items.length < 2 || !ordered.every((item, index) => canEditObject(item, "copy") && canEditObject(item, "order") && item.container === ordered[0].container && item.position === ordered[0].position + index);
	el.ungroupObjectButton.disabled = items.length !== 1 || Boolean(items[0].richText) || !canEditObject(items[0], "ungroup");
	el.copyStyleButton.disabled = items.length !== 1 || !canCopyStyle(items[0]);
	el.pasteStyleButton.disabled = !state.styleClipboard || !items.every(item => item.type === state.styleClipboard && canCopyStyle(item));
	el.exportSelectionButton.disabled = !items.length || items.some(item => item.type === "Signature");
	const clip = workspace.objectClipboard;
	const pasteParent = items.length === 1 && items[0].type === "CompositeObject" && !items[0].richText && canEditObject(items[0], "children")
		? items[0].id : pasteScopeParent(canvasEditor.selected);
	const blockedContainer = items.length === 1 && items[0].type === "CompositeObject" && !items[0].richText && !canEditObject(items[0], "children");
	el.pasteIntoButton.disabled = !(clip && state.objectClipboardToken === clip.token) || !pageCan("insert") || blockedContainer;
	el.pasteIntoButton.textContent = pasteParent ? "粘入容器" : "粘贴";
	const shared = (key, fallback) => items.every(item => (item[key] ?? fallback) === (items[0][key] ?? fallback)) ? items[0][key] ?? fallback : null;
	el.objectLinkFields.hidden = items.length !== 1 || items[0].scoped || items[0].type === "Annotation";
	syncObjectLink(items[0]);
	el.objectBorderFields.hidden = items.length !== 1 || items[0].scoped || items[0].type !== "ImageObject";
	const border = items[0].borderStyle ? JSON.parse(items[0].borderStyle) : null;
	el.borderEnabled.checked = Boolean(border);
	el.borderWidth.value = String(border?.LineWidth ?? .353);
	el.borderHorizontal.value = String(border?.HorizonalCornerRadius ?? 0);
	el.borderVertical.value = String(border?.VerticalCornerRadius ?? 0);
	el.borderColor.value = items[0].borderColor || "#000000";
	el.borderColor.disabled = Boolean(border && !items[0].borderColor);
	el.borderColor.hidden = el.borderColor.disabled;
	el.borderColorOriginal.hidden = !el.borderColor.disabled;
	state.borderOriginal = {
		Enabled: el.borderEnabled.checked, LineWidth: el.borderWidth.value,
		HorizontalRadius: el.borderHorizontal.value, VerticalRadius: el.borderVertical.value,
		Color: el.borderColor.value, unlocked: false
	};
	el.objectGradientFields.hidden = items.length !== 1 || items[0].scoped || items[0].type !== "PathObject" || !items[0].paintSize || !canEditObject(items[0], "paint");
	state.gradientForms = {};
	for (const target of ["fill", "stroke"]) {
		const gradient = items[0][`${target}Gradient`], base = gradient ? JSON.parse(gradient.paint) : null;
		const node = base?.AxialShd || base?.RadialShd;
		const start = node?.StartPoint.split(/\s+/).map(Number), end = node?.EndPoint.split(/\s+/).map(Number);
		const form = {
			kind: base?.AxialShd ? "linear" : base?.RadialShd ? "radial" : "keep",
			angle: String(base?.AxialShd ? Math.atan2(end[1] - start[1], end[0] - start[0]) * 180 / Math.PI : 0),
			stops: gradient ? gradient.stops.map((stop, i) => ({ position: String(stop.position), color: stop.color, transparency: String(stop.transparency), source: node.Segment[i] }))
				: [{ position: "0", color: "#000000", transparency: "0" }, { position: "100", color: "#ffffff", transparency: "0" }]
		};
		state.gradientForms[target] = { base, form, original: JSON.stringify(form) };
	}
	el.gradientTarget.value = "fill";
	loadGradientForm("fill");
	state.patternForms = {};
	for (const target of ["fill", "stroke"]) {
		const pattern = items.length === 1 && !items[0].scoped && !items[0].richText ? items[0][`${target}Pattern`] : null;
		if (pattern) state.patternForms[target] = Object.fromEntries(Object.entries(pattern).map(([key, value]) => [key, String(value)]));
	}
	state.patternOriginal = JSON.stringify(state.patternForms);
	el.objectPatternFields.hidden = !Object.keys(state.patternForms).length;
	el.patternTarget.disabled = Object.keys(state.patternForms).length < 2;
	el.patternTarget.value = state.patternForms.fill ? "fill" : "stroke";
	loadPatternForm(el.patternTarget.value);
	const alpha = items.some(item => item.alphaMixed) ? null : shared("alpha", 255), dash = shared("dashPattern", "");
	el.objectOpacity.value = alpha === null ? "" : String(Math.round((1 - alpha / 255) * 10000) / 100);
	el.objectOpacity.placeholder = alpha === null ? "混合" : "";
	el.objectStrokeFields.hidden = !items.every(item => item.type === "PathObject" && (!item.scoped || canEditObject(item, "paint")));
	const dashPresets = { "": "solid", "3 2": "dash", "0.3 1.5": "dot", "3 1.5 0.3 1.5": "dashdot" };
	const normalizedDash = dash === null ? null : dash.trim().replace(/\s+/g, " ");
	el.objectDash.value = normalizedDash === null ? "mixed" : dashPresets[normalizedDash] || "custom";
	el.objectDashPattern.value = dash || "";
	el.objectDashRow.hidden = el.objectDash.value !== "custom";
	el.objectDashPattern.required = !el.objectStrokeFields.hidden && !el.objectDashRow.hidden;
	el.objectDashOffset.value = shared("dashOffset", 0) ?? "";
	el.objectCap.value = shared("cap", "") || (shared("cap", "") === null ? "mixed" : "Butt");
	el.objectJoin.value = shared("join", "") || (shared("join", "") === null ? "mixed" : "Miter");
	state.styleOriginal = Object.fromEntries(["objectOpacity", "objectDash", "objectDashPattern", "objectDashOffset", "objectCap", "objectJoin"].map(key => [key, el[key].value]));
	el.objectStyleStatus.textContent = "";
	el.objectStylePanel.showModal();
}

function readObjectStyle(item = canvasEditor.selected) {
	const style = {}, changed = key => el[key].value !== state.styleOriginal[key];
	if (!el.objectLinkFields.hidden) {
		const original = state.objectLinkOriginal, kind = el.objectLinkKind.value;
		if (kind !== "keep" && (kind !== original.kind || kind === "uri" && el.objectLinkAddress.value !== original.address || kind === "page" && el.objectLinkPage.value !== original.page)) {
			style.link = kind === "none" ? null : JSON.stringify(kind === "uri"
				? { URI: { ...original.link?.URI, URI: el.objectLinkAddress.value.trim() } }
				: { Dest: { ...(original.link?.Goto?.Dest || { Type: "Fit" }), PageID: state.doc.pages[Number(el.objectLinkPage.value) - 1].id } });
		}
	}
	if (!el.objectBorderFields.hidden) {
		const border = {};
		if (el.borderEnabled.checked !== state.borderOriginal.Enabled) border.Enabled = el.borderEnabled.checked;
		if (el.borderEnabled.checked) {
			for (const [input, key] of [[el.borderWidth, "LineWidth"], [el.borderHorizontal, "HorizontalRadius"], [el.borderVertical, "VerticalRadius"]]) {
				if (input.value !== state.borderOriginal[key] || !state.borderOriginal.Enabled) border[key] = Number(input.value);
			}
			if (!el.borderColor.disabled && (el.borderColor.value !== state.borderOriginal.Color || !state.borderOriginal.Enabled || state.borderOriginal.unlocked)) {
				border.Color = { Value: el.borderColor.value };
			}
		}
		if (Object.keys(border).length) style.borderStyle = JSON.stringify(border);
	}
	if (!el.objectGradientFields.hidden) {
		state.gradientForms[state.gradientTarget].form = gradientForm();
		for (const target of ["fill", "stroke"]) {
			const { base, form, original } = state.gradientForms[target];
			if (form.kind === "keep" || JSON.stringify(form) === original) continue;
			if (form.kind === "none") {
				if (base) {
					const solidColor = item[`${target}Color`] || form.stops[0]?.color || "#000000";
					style[`${target}Paint`] = JSON.stringify({ Value: solidColor });
				}
				continue;
			}
			const [width, height] = item.paintSize;
			const previous = JSON.parse(original);
			const Segment = form.stops.map(stop => {
				const old = previous.stops.find(entry => entry.source && JSON.stringify(entry.source) === JSON.stringify(stop.source));
				const Color = old && old.color === stop.color ? { ...stop.source.Color } : { Value: stop.color };
				if (!old || old.transparency !== stop.transparency || old.color !== stop.color) Color.Alpha = Math.round(255 * (1 - Number(stop.transparency) / 100));
				return { Position: Number(stop.position) / 100, Color };
			}).sort((a, b) => a.Position - b.Position);
			const angle = Number(form.angle) * Math.PI / 180, x = Math.cos(angle), y = Math.sin(angle);
			const length = Math.abs(width * x) + Math.abs(height * y);
			let paint = form.kind === "linear"
				? { AxialShd: { StartPoint: `${width / 2 - x * length / 2} ${height / 2 - y * length / 2}`, EndPoint: `${width / 2 + x * length / 2} ${height / 2 + y * length / 2}`, Extend: "3", Segment } }
				: { RadialShd: { StartPoint: `${width / 2} ${height / 2}`, EndPoint: `${width / 2} ${height / 2}`, EndRadius: Math.max(width, height) / 2, Extend: "3", Segment } };
			if (base && form.kind === previous.kind) {
				paint = JSON.parse(JSON.stringify(base));
				const node = paint.AxialShd || paint.RadialShd;
				node.Segment = Segment;
				if (paint.AxialShd && form.angle !== previous.angle) {
					const start = node.StartPoint.split(/\s+/).map(Number), end = node.EndPoint.split(/\s+/).map(Number);
					const half = Math.hypot(end[0] - start[0], end[1] - start[1]) / 2, cx = (start[0] + end[0]) / 2, cy = (start[1] + end[1]) / 2;
					node.StartPoint = `${cx - x * half} ${cy - y * half}`;
					node.EndPoint = `${cx + x * half} ${cy + y * half}`;
				}
			}
			style[`${target}Paint`] = JSON.stringify(paint);
			style[target] = true;
		}
	}
	if (!el.objectPatternFields.hidden) {
		state.patternForms[state.patternTarget] = patternForm();
		const original = JSON.parse(state.patternOriginal);
		for (const [target, form] of Object.entries(state.patternForms)) {
			const pattern = {};
			for (const [key, field] of [["width", "Width"], ["height", "Height"], ["xStep", "XStep"], ["yStep", "YStep"], ["ctm", "CTM"]]) {
				if (form[key] !== original[target][key]) pattern[field] = key === "ctm" ? form[key].trim() : Number(form[key]);
			}
			if (Object.keys(pattern).length) style[`${target}PatternStyle`] = JSON.stringify(pattern);
		}
	}
	if (changed("objectOpacity") && el.objectOpacity.value !== "") style.alpha = Math.round((1 - Number(el.objectOpacity.value) / 100) * 255);
	if (!el.objectStrokeFields.hidden) {
		if (changed("objectDash") || changed("objectDashPattern")) {
			const patterns = { solid: "", dash: "3 2", dot: "0.3 1.5", dashdot: "3 1.5 0.3 1.5", custom: el.objectDashPattern.value.trim() };
			if (el.objectDash.value in patterns) style.dashPattern = patterns[el.objectDash.value];
		}
		if (changed("objectDashOffset") && el.objectDashOffset.value !== "") style.dashOffset = Number(el.objectDashOffset.value);
		if (changed("objectCap") && el.objectCap.value !== "mixed") style.cap = el.objectCap.value;
		if (changed("objectJoin") && el.objectJoin.value !== "mixed") style.join = el.objectJoin.value;
	}
	return style;
}

function updateObjectLinkFields() {
	const kind = el.objectLinkKind.value, visible = !el.objectLinkFields.hidden;
	el.objectLinkAddressRow.hidden = !visible || kind !== "uri";
	el.objectLinkPageRow.hidden = !visible || kind !== "page";
	el.objectLinkAddress.disabled = el.objectLinkAddressRow.hidden;
	el.objectLinkPage.disabled = el.objectLinkPageRow.hidden;
	el.objectLinkAddress.required = visible && kind === "uri";
	el.objectLinkPage.required = visible && kind === "page";
}

function gradientForm() {
	return {
		kind: el.gradientKind.value, angle: el.gradientAngle.value,
		stops: [...el.gradientStops.children].map(row => ({ position: row.children[1].value, color: row.children[0].value, transparency: row.children[2].value, source: row.paintSource }))
	};
}

function loadGradientForm(target) {
	state.gradientTarget = target;
	const form = state.gradientForms[target].form;
	el.gradientKind.value = form.kind;
	el.gradientAngle.value = form.angle;
	const hasGradient = form.kind === "linear" || form.kind === "radial";
	el.gradientControls.hidden = !hasGradient;
	el.gradientAngle.disabled = form.kind !== "linear";
	el.gradientStops.replaceChildren();
	for (const stop of form.stops) addGradientStop(stop.position, stop.color, stop.transparency, stop.source);
}

function patternForm() {
	return { width: el.patternWidth.value, height: el.patternHeight.value, xStep: el.patternXStep.value, yStep: el.patternYStep.value, ctm: el.patternCTM.value };
}

function loadPatternForm(target) {
	state.patternTarget = target;
	const pattern = state.patternForms[target];
	for (const [input, key] of [[el.patternWidth, "width"], [el.patternHeight, "height"], [el.patternXStep, "xStep"], [el.patternYStep, "yStep"], [el.patternCTM, "ctm"]]) {
		input.value = pattern?.[key] ?? "";
		input.disabled = !pattern;
	}
}

function addGradientStop(position, color, transparency, source) {
	const row = document.createElement("div");
	row.paintSource = source;
	row.className = "gradient-stop-row";
	for (const [type, value] of [["color", color], ["number", position], ["number", transparency]]) {
		const input = document.createElement("input");
		input.type = type;
		if (type === "color") input.className = "color-input";
		input.value = value;
		input.disabled = el.gradientKind.value !== "linear" && el.gradientKind.value !== "radial";
		if (type === "number") { input.min = "0"; input.max = "100"; input.step = "any"; input.required = true; }
		row.append(input);
	}
	const remove = document.createElement("button");
	remove.type = "button";
	remove.className = "icon-button remove-button";
	remove.title = "删除色标";
	remove.addEventListener("click", () => row.remove());
	row.append(remove);
	el.gradientStops.append(row);
}

function openOutlinePanel(action) {
	state.outlineAction = action;
	el.outlinePanelTitle.textContent = { add: "新增目录", update: "编辑目录", delete: "删除目录", move: "移动目录" }[action];
	let outline = null, items = state.doc.outlines || [];
	for (const index of state.outlineSelection || []) { outline = items[index]; items = outline.children || []; }
	el.outlineTitle.value = action === "add" ? "" : outline.title;
	el.outlinePage.value = action === "add" ? String(state.pageIndex + 1) : outline.page || "";
	el.outlinePage.max = String(state.doc.pageCount);
	el.outlineParent.replaceChildren();
	const addOption = (path, title) => {
		const option = document.createElement("option");
		option.value = JSON.stringify(path);
		option.textContent = title;
		option.title = title;
		el.outlineParent.append(option);
	};
	addOption([], "无");
	const walk = (items, path = []) => items.forEach((item, index) => {
		const next = [...path, index];
		if (action === "move" && state.outlineSelection.every((part, i) => next[i] === part)) return;
		addOption(next, `${"　".repeat(path.length)}${item.title}`);
		walk(item.children || [], next);
	});
	walk(state.doc.outlines || []);
	el.outlineParent.value = JSON.stringify(action === "add" ? state.outlineSelection || [] : state.outlineSelection.slice(0, -1));
	el.outlineParent.disabled = action !== "add" && action !== "move";
	el.outlineTitle.disabled = el.outlinePage.disabled = action === "delete" || action === "move";
	el.outlinePositionRow.hidden = action !== "move";
	el.outlinePosition.disabled = action !== "move";
	updateOutlinePosition();
	el.outlineSubmit.textContent = { add: "新增", update: "确定", delete: "删除", move: "确定" }[action];
	el.outlineStatus.textContent = action === "delete" && outline.children?.length ? "同时删除子目录" : "";
	el.outlinePanel.showModal();
}

function outlineChildren(outlines, path) {
	for (const index of path) outlines = outlines[index].children || [];
	return outlines;
}

function outlinePathKey(path) {
	return path?.length ? path.join(".") : "";
}

function sameOutlinePath(a, b) {
	if (a === b) return true;
	if (!a || !b || a.length !== b.length) return false;
	for (let i = 0; i < a.length; i++) if (a[i] !== b[i]) return false;
	return true;
}

function updateOutlinePosition() {
	if (state.outlineAction !== "move") return;
	const parent = JSON.parse(el.outlineParent.value);
	const same = sameOutlinePath(parent, state.outlineSelection.slice(0, -1));
	const count = outlineChildren(state.doc.outlines, parent).length + (same ? 0 : 1);
	el.outlinePosition.max = String(count);
	el.outlinePosition.value = String(same ? state.outlineSelection.at(-1) + 1 : count);
}

function remapOutlineExpansion(name, args, next) {
	const roots = state.doc.outlines || [], expanded = new Map();
	const walk = (items, visit, path = []) => items.forEach((item, index) => {
		const current = [...path, index];
		visit(item, outlinePathKey(current));
		walk(item.children || [], visit, current);
	});
	walk(roots, (item, key) => expanded.set(item, state.outlineExpanded.get(key) ?? item.expanded));
	const moving = name === "ofdgoMoveOutline", action = moving ? "move" : args[0], source = moving ? args[0] : args[1];
	let item;
	if (action === "move" || action === "delete") item = outlineChildren(roots, source.slice(0, -1)).splice(source.at(-1), 1)[0];
	if (action === "move" || action === "add") {
		let children = roots;
		for (const index of next.slice(0, -1)) {
			expanded.set(children[index], true);
			children = children[index].children ||= [];
		}
		children.splice(next.at(-1), 0, item || {});
	}
	state.outlineExpanded.clear();
	walk(roots, (item, key) => state.outlineExpanded.set(key, Boolean(expanded.get(item))));
}

function openImportPanel(documents = false) {
	if (!state.editing || document.body.hasAttribute("data-busy")) return;
	state.importSeq++;
	state.importPageCount = 0;
	state.importDocumentCount = 0;
	state.importDocumentMode = documents;
	el.importTitle.textContent = documents ? "导入文档" : "插入页面";
	state.importEncrypted = false;
	el.importForm.reset();
	el.importCancel.disabled = false;
	el.importStatus.textContent = "";
	el.importDocuments.replaceChildren();
	el.importDocuments.hidden = true;
	el.importPagesLabel.textContent = documents ? "文档" : "页码";
	el.importPages.removeAttribute("title");
	el.importPositionRow.hidden = documents;
	el.importOutlinesRow.hidden = documents;
	el.importSubmit.textContent = documents ? "导入" : "插入";
	el.importSubmit.disabled = true;
	el.importPagesRow.hidden = true;
	el.importPages.disabled = true;
	el.importPages.required = false;
	updateImportControls();
	el.importPanel.showModal();
}

function selectedImportDocuments() {
	return Array.from(el.importDocuments.children, row => row.children[0]).filter(input => input.checked).map(input => input.value).join(",");
}

function updateImportControls(busy = document.body.hasAttribute("data-busy")) {
	const custom = el.importRange.value === "custom";
	const documents = state.importDocumentMode;
	const count = documents ? state.importDocumentCount : state.importPageCount;
	el.importRange.disabled = busy || !count;
	el.importDocuments.hidden = !documents || !custom || !count;
	for (const row of el.importDocuments.children) row.children[0].disabled = busy;
	el.importPagesRow.hidden = documents || !custom;
	el.importPages.disabled = busy || documents || !custom;
	el.importPages.required = !documents && custom;
	el.importSubmit.disabled = busy || !count || (documents && custom && !selectedImportDocuments());
}

async function loadImportFile() {
	const tab = documentTab(), state = tab.state, wasmSeq = state.wasmSeq;
	const callWASM = (name, ...args) => callTabWASM(tab, name, ...args);
	const file = el.importFile.files[0];
	const previous = state.importFile;
	state.importFile = file || null;
	if (previous && previous !== file) releaseNative(previous);
	const importSeq = ++state.importSeq;
	const valid = () => !tab.closed && wasmSeq === state.wasmSeq && importSeq === state.importSeq;
	const panelOpen = () => Boolean(documentDialogs?.current(tab)?.stack.includes(el.importPanel));
	const active = () => valid() && isForegroundDocument(tab);
	const update = action => {
		if (!valid() || !panelOpen()) return;
		if (active()) action();
		else documentDialogs.updateFor(tab, el.importPanel, () => { if (active() && panelOpen()) action(); });
	};
	state.importPageCount = 0;
	state.importDocumentCount = 0;
	el.importDocuments.replaceChildren();
	state.importEncrypted = false;
	el.importSubmit.disabled = true;
	el.importStatus.textContent = "";
	tab.importLoadingSeq = importSeq;
	setBusy(true, "", 0, "", tab);
	try {
		const data = file ? await documentBytes(file) : null;
		if (!valid() || !panelOpen()) {
			if (state.importFile === file) state.importFile = null;
			await releaseNative(file);
			return;
		}
		const info = data ? await openWithCredentials(null, importSeq, data, true, false, tab) : (await callWASM("ofdgoClearImport"), null);
		if (!valid() || !panelOpen()) {
			if (!tab.closed && wasmSeq === state.wasmSeq && importSeq === state.importSeq) await callWASM("ofdgoClearImport").catch(() => {});
			if (state.importFile === file) state.importFile = null;
			await releaseNative(file);
			return;
		}
		state.importPageCount = info?.pageCount || 0;
		state.importDocumentCount = info?.documentCount || 0;
		state.importEncrypted = Boolean(info?.encrypted);
		update(() => {
			if (state.importDocumentMode) {
				el.importDocuments.replaceChildren(...(info?.documents || []).map(entry => {
					const row = document.createElement("label");
					const input = document.createElement("input");
					input.type = "checkbox";
					input.value = String(entry.index + 1);
					const name = document.createElement("span");
					name.textContent = `${entry.index + 1} · ${entry.title || "未命名"}`;
					row.append(input, name);
					return row;
				}));
				el.importStatus.textContent = `共${state.importDocumentCount}个文档${info?.documentsSigned || state.doc.signatureCount ? " · 合并后需验签" : ""}`;
			} else {
				el.importStatus.textContent = info?.signed ? "保留签章外观，原签名不再有效" : "";
			}
			el.importSubmit.disabled = !(state.importDocumentMode ? state.importDocumentCount : state.importPageCount);
			updateImportControls(false);
		});
	} catch (err) {
		update(() => {
			el.importStatus.textContent = err.message;
			updateImportControls(false);
		});
	} finally {
		if (tab.importLoadingSeq === importSeq) tab.importLoadingSeq = 0;
		if (!tab.closed && wasmSeq === state.wasmSeq && importSeq === state.importSeq) setBusy(false, "", 0, "", tab);
	}
}

function pageRotateValue() {
	for (const radio of [el.pageRotateNone, el.pageRotateCW, el.pageRotateCCW, el.pageRotate180]) {
		if (radio.checked) return radio.value;
	}
	return "0";
}

function syncPagePanelRequired() {
	const angle = Number(pageRotateValue());
	const hasCrop = (Number(el.pageCropTop.value) || 0) > 0 || (Number(el.pageCropRight.value) || 0) > 0 || (Number(el.pageCropBottom.value) || 0) > 0 || (Number(el.pageCropLeft.value) || 0) > 0;
	el.pageWidth.required = el.pageHeight.required = angle === 0 && !hasCrop;
}

function openPagePanel() {
	if (!state.editing || document.body.hasAttribute("data-busy")) {
		return;
	}
	const pages = selectedPageIndexes().map(index => state.doc.pages[index]);
	if (!pages.length) return;
	for (const [input, key] of [[el.pageWidth, "width"], [el.pageHeight, "height"]]) {
		const same = pages.every(page => page[key] === pages[0][key]);
		input.value = same ? String(pages[0][key]) : "";
		input.placeholder = same ? "" : "混合";
	}
	el.pagePanel.dataset.initWidth = el.pageWidth.value;
	el.pagePanel.dataset.initHeight = el.pageHeight.value;
	el.pageRotateNone.checked = true;
	el.pageCropTop.value = el.pageCropBottom.value = el.pageCropLeft.value = el.pageCropRight.value = "0";
	el.pageCropFields.open = false;
	el.pageRangeRow.hidden = pages.length === 1;
	el.pageRange.textContent = `共${pages.length}页`;
	el.pageRange.title = selectedPageRange();
	el.pageStatus.textContent = "";
	updatePageDirection();
	syncPagePanelRequired();
	el.pagePanel.showModal();
}

function updatePageDirection() {
	const width = Number(el.pageWidth.value), height = Number(el.pageHeight.value);
	const complete = el.pageWidth.value !== "" && el.pageHeight.value !== "";
	const square = complete && Number.isFinite(width) && Number.isFinite(height) && Math.abs(width - height) <= 1e-6;
	el.pagePortrait.disabled = el.pageLandscape.disabled = !complete || square;
	const landscape = width > height;
	el.pageLandscape.checked = complete && !square && landscape;
	el.pagePortrait.checked = complete && !square && !landscape;
}

function documentTab() {
	if (!workspace.active) {
		const tab = createDocumentTab(state);
		tab.resources = resourceManager;
		tab.settings = settings;
		tab.invoice = invoicePanel;
		workspace.tabs.push(tab);
		workspace.active = tab;
	}
	return workspace.active;
}

function isForegroundDocument(tab) {
	return !tab.closed && workspace.active === tab;
}

function applyTitleBarInfo(info) {
	if (!info || !info.height) return;
	workspace.titleBarReady = true;
	document.documentElement.toggleAttribute("data-window-material", info.material === "micaAlt" || info.material === "acrylic");
	document.body.style.setProperty("--titlebar-height", `${info.height}px`);
	el.documentTitleBar.style.setProperty("--titlebar-left", `${info.left}px`);
	el.documentTitleBar.style.setProperty("--titlebar-right", `${info.right}px`);
	el.documentTitleBar.dataset.active = String(info.active);
	el.documentTitleBar.dataset.maximized = String(info.maximized);
	revealPanelTab(el.documentTabs);
	updateTitleBarRegions();
}

function updateTitleBarIcons() {
	const scale = window.devicePixelRatio;
	el.documentTitleBar.style.setProperty("--titlebar-icon-size", `${Math.floor(10 * scale) / scale}px`);
	el.documentTitleBar.style.setProperty("--titlebar-settings-icon-size", `${Math.floor(12 * scale) / scale}px`);
	const icons = [...el.documentTitleBar.querySelectorAll(".close-icon, .new-icon, .settings-icon, .update-icon")];
	for (const icon of icons) icon.style.inset = "";
	const offsets = icons.map(icon => {
		const bounds = icon.getBoundingClientRect();
		return `${Math.round(bounds.y * scale) / scale - bounds.y}px auto auto ${Math.round(bounds.x * scale) / scale - bounds.x}px`;
	});
	icons.forEach((icon, index) => icon.style.inset = offsets[index]);
}

function updateTitleBarRegions() {
	updateTitleBarIcons();
	if (!nativeHost || !workspace.titleBarReady) return;
	const bounds = el.documentTitleBar.querySelector(".document-title-drag").getBoundingClientRect();
	const regions = bounds.width > 0 && bounds.height > 0 ? [{x: bounds.x, y: bounds.y, width: bounds.width, height: bounds.height}] : [];
	workspace.dragRegions = regions;
	if (workspace.dragUpdating) return;
	workspace.dragUpdating = true;
	Promise.resolve().then(async () => {
		while (workspace.dragRegions) {
			const regions = workspace.dragRegions;
			workspace.dragRegions = null;
			await nativeHost.notify("window.drag", {regions});
		}
	}).catch(error => showError(error, false)).finally(() => {
		workspace.dragUpdating = false;
		if (workspace.dragRegions) updateTitleBarRegions();
	});
}

const launchWaiters = [];

function notifyLaunchWaiters() {
	for (const resolve of launchWaiters.splice(0)) resolve();
}

function waitLaunchRetry(ms = 100) {
	return new Promise(resolve => {
		const done = () => {
			clearTimeout(timer);
			const index = launchWaiters.indexOf(done);
			if (index >= 0) launchWaiters.splice(index, 1);
			resolve();
		};
		const timer = setTimeout(done, ms);
		launchWaiters.push(done);
	});
}

function abortTabCredentials(tab) {
	const request = tab?.credentials;
	if (!request) return;
	if (request === credentialRequest) {
		finishCredentials(null);
		return;
	}
	tab.credentials = null;
	documentDialogs.closeFor(tab, el.credentialsPanel);
	request.resolve(null);
	notifyCredentialsAvailable();
}

function abortAllCredentials() {
	for (const tab of workspace.tabs) {
		if (tab.credentials && tab.credentials !== credentialRequest) abortTabCredentials(tab);
	}
	if (credentialRequest) finishCredentials(null);
	for (const tab of workspace.tabs) abortTabCredentials(tab);
}

async function closeWorkspace() {
	nativeHost?.call("closing.ack", {}).catch(() => {});
	if (workspace.closing) return;
	workspace.closing = true;
	notifyLaunchWaiters();
	try {
		for (const tab of workspace.tabs) cancelDocumentPreparation(tab);
		await Promise.all(workspace.tabs.filter(tab => tab.state.saving && tab.saveCompletion).map(tab => tab.saveCompletion));
		if (workspace.tabs.some(tab => tab.state.saving)) { setStatus("文档正在保存，请稍后关闭"); return; }
		if (batch.running) {
			if (!await requestConfirmation("批量转换尚未完成，是否退出？", null)) return;
			cancelBatch();
			if (batchElements.Panel.open) batchElements.Panel.close();
		}
		if (workspace.tabs.some(tab => tab.opening || tab.state.exporting)) {
			if (!await requestConfirmation("文档正在处理，是否取消并退出？", null)) return;
			for (const tab of workspace.tabs) {
				tab.opening?.controller.abort();
				abortTabCredentials(tab);
				tab.download?.abort();
				if (tab.state.exportCancel) tab.state.exportCancel();
				const requestID = operationRequest(tab)?.id || tab.state.exportRequestID;
				if (requestID) cancelOperation(requestID);
			}
			notifyLaunchWaiters();
		}
		if (!document.body.hasAttribute("data-busy") && !formDialogOpen()) {
			const flushed = flushEditorInputs();
			if (flushed && await flushed === false) return;
			if (canvasEditor.inkQueue?.length || canvasEditor.inkFlushing || canvasEditor.inkFlushPromise) await canvasEditor.flushInk();
			if (canvasEditor.nudge || canvasEditor.nudgeCommit) await canvasEditor.commitNudge();
		}
		for (const tab of [...workspace.tabs]) {
			if (!tab.closed && (tab.lightEditTask || tab.lightEditPromise || tab.lightEditQueue)) await waitLightEdit(tab);
		}
		const activeDirty = state.dirty || canvasEditor.textChanged() || canvasEditor.cropChanged() || canvasEditor.nudgeChanged()
			|| Boolean(canvasEditor.inkQueue?.length || canvasEditor.inkFlushing || documentTab().lightEditTask || documentTab().lightEditQueue);
		const dirty = activeDirty || workspace.tabs.some(tab => tab.state.dirty || hasPendingCanvasEdit(tab));
		if (dirty && !workspace.switching && !workspace.tabs.some(tab => tab.closing)) {
			if (sealPreview) finishSealPosition(false);
			for (const panel of [el.aboutPanel, el.appearancePanel, el.objectPicker, ...(!state.annotationEdit ? [el.annotationNote] : []), ...(!batch.running ? [batchElements.Panel] : [])]) {
				if (panel.open) panel.close();
			}
		}
		if (dirty && (workspace.switching || workspace.tabs.some(tab => tab.closing))) {
			setStatus("操作正在进行，请完成或取消后关闭");
			return;
		}
		if (!dirty) {
			await closeApplicationWindow();
			return;
		}
		const count = workspace.tabs.filter(tab => tab.state.dirty || (tab === workspace.active
			? canvasEditor.textChanged() || canvasEditor.cropChanged() || canvasEditor.nudgeChanged() || Boolean(canvasEditor.inkQueue?.length || canvasEditor.inkFlushing || tab.lightEditTask || tab.lightEditQueue)
			: hasPendingCanvasEdit(tab))).length;
		const canSave = !formDialogOpen() && !(activeDirty && document.body.hasAttribute("data-busy"));
		const action = await requestCloseAction("退出程序", `有${count}个文档尚未保存`, canSave ? "保存" : null);
		if (action === "cancel") return;
		if (action === "save") {
			if (!await commitDocumentView()) return;
			for (const tab of workspace.tabs) {
				if (!tab.state.dirty) continue;
				if (!await activateDocumentTab(tab, true)) return;
				if (!await exportFile(true, null, "ofd", false) || tab.state.dirty) return;
			}
		}
		await closeApplicationWindow();
	} finally {
		workspace.closing = false;
	}
}

function restoreCloseProtection() {
	updateWorkspaceDirty();
	if (batch.running) window.addEventListener("beforeunload", warnBatch);
}

async function closeApplicationWindow() {
	abortAllCredentials();
	notifyLaunchWaiters();
	await nativeHost?.waitLaunch?.();
	await window.ofdgoTheme.flush();
	window.removeEventListener("beforeunload", warnUnsaved);
	window.removeEventListener("beforeunload", warnBatch);
	let closed = false;
	try {
		closed = await nativeHost.call("window.close", {});
	} finally {
		if (!closed) restoreCloseProtection();
	}
}

function createDocumentTab(value = createDocumentState()) {
	return { id: ++workspace.nextID, state: value, resources: createResourceManager(), settings: createSettings(),
		invoice: createInvoicePanel(), stamp: createStampDraft(), worker: null, promise: null, closed: false, localFonts: [], fontDataCache: new Map(), fontDataBytes: 0, view: null, status: STATUS.ready,
		busy: false, exportingSelection: false, lightEditTask: false, lightEditPromise: null, lightEditQueue: null, editPreparing: false, editSwitching: false, progress: null, opening: null, importLoadingSeq: 0, loadingSeq: 0, pendingAutoFonts: false, touched: Date.now() };
}

function clearTabPageCaches(targetState = state, options = null) {
	pageView.clearPageCaches(targetState, options);
}

function readTabFontData(tab, font) {
	let entry = tab.fontDataCache.get(font);
	if (entry) {
		tab.fontDataCache.delete(font);
		tab.fontDataCache.set(font, entry);
		return entry.promise;
	}
	const created = { promise: null, bytes: 0 };
	created.promise = Promise.resolve(fontManager.read(font)).then(bytes => {
		created.bytes = bytes?.byteLength || 0;
		if (tab.fontDataCache.get(font) === created) {
			tab.fontDataBytes += created.bytes;
			while ((tab.fontDataCache.size > 32 || tab.fontDataBytes > 64 * 1024 * 1024) && tab.fontDataCache.size > 1) {
				const oldestKey = tab.fontDataCache.keys().next().value;
				if (oldestKey === font) break;
				const oldest = tab.fontDataCache.get(oldestKey);
				tab.fontDataCache.delete(oldestKey);
				tab.fontDataBytes = Math.max(0, tab.fontDataBytes - (oldest?.bytes || 0));
			}
		}
		return bytes;
	}, err => {
		if (tab.fontDataCache.get(font) === created) {
			tab.fontDataCache.delete(font);
			tab.fontDataBytes = Math.max(0, tab.fontDataBytes - created.bytes);
		}
		throw err;
	});
	tab.fontDataCache.set(font, created);
	return created.promise;
}

function advanceDocumentSequence(keepSession = false) {
	state.openSeq = workspace.sequence = Math.max(workspace.sequence, state.openSeq) + 1;
	if (!keepSession) state.sessionSeq = state.openSeq;
	return state.openSeq;
}

function copyApplicationPreferences(target) {
	for (const key of ["showPages", "showMeta", "exportFormats"]) target[key] = state[key];
	const { fontChoice, ...defaults } = state.textDefaults;
	target.textDefaults = { ...defaults, ...(target.textDefaults.fontChoice ? {fontChoice: target.textDefaults.fontChoice} : {}) };
}

function renderDocumentTabs() {
	documentTab();
	const focused = el.documentTabs.contains(document.activeElement) ? document.activeElement.closest(".document-tab")?.dataset.id : null;
	el.documentTabs.replaceChildren();
	for (const tab of workspace.tabs) {
		const item = document.createElement("div");
		item.className = "document-tab";
		item.dataset.id = String(tab.id);
		item.dataset.selected = String(tab === workspace.active);
		item.tabIndex = tab === workspace.active ? 0 : -1;
		item.draggable = true;
		const name = document.createElement("span");
		name.className = "document-tab-name";
		const title = tab.state.doc || tab.opening || tab.error ? tab.state.fileName : "新标签";
		name.textContent = `${tab.state.dirty ? "● " : ""}${title}`;
		item.title = `${title}${tab.opening ? ` · ${STATUS.opening}` : tab.state.saving ? " · 正在保存" : tab.error ? ` · ${tab.error}` : ""}`;
		item.dataset.loading = String(Boolean(tab.opening));
		item.dataset.error = String(Boolean(tab.error));
		if (tab.error) name.textContent = `! ${name.textContent}`;
		const close = document.createElement("button");
		close.type = "button";
		close.className = "document-tab-close";
		close.title = "关闭";
		const icon = document.createElement("span");
		icon.className = "close-icon";
		close.append(icon);
		close.disabled = !nativeHost && !tab.state.doc && !tab.opening && !tab.error && workspace.tabs.length === 1;
		close.addEventListener("click", async event => {
			event.stopPropagation();
			await closeTab(tab);
		});
		item.append(name, close);
		item.addEventListener("click", () => activateDocumentTab(tab));
		item.addEventListener("auxclick", async event => {
			if (event.button !== 1) return;
			event.preventDefault();
			await closeTab(tab);
		});
		item.addEventListener("dragstart", event => {
			if (event.target.closest("button")) { event.preventDefault(); return; }
			event.dataTransfer.setData("application/x-ofdgo-tab", String(tab.id));
			event.dataTransfer.effectAllowed = "move";
		});
		item.addEventListener("dragover", event => {
			if (Array.from(event.dataTransfer.types).includes("application/x-ofdgo-tab")) { event.preventDefault(); event.dataTransfer.dropEffect = "move"; }
		});
		item.addEventListener("drop", event => {
			const index = workspace.tabs.findIndex(value => String(value.id) === event.dataTransfer.getData("application/x-ofdgo-tab"));
			if (index < 0) return;
			event.preventDefault();
			event.stopPropagation();
			const bounds = item.getBoundingClientRect();
			const after = event.clientX > bounds.left + bounds.width / 2;
			const [moved] = workspace.tabs.splice(index, 1);
			if (moved === tab) workspace.tabs.splice(index, 0, moved);
			else workspace.tabs.splice(workspace.tabs.indexOf(tab) + Number(after), 0, moved);
			renderDocumentTabs();
		});
		item.addEventListener("keydown", async event => {
			if (!["ArrowLeft", "ArrowRight", "Home", "End", "Delete"].includes(event.key) || event.target !== item) return;
			event.preventDefault();
			if (event.key === "Delete") { await closeTab(tab); return; }
			const index = workspace.tabs.indexOf(tab), count = workspace.tabs.length;
			const next = event.key === "Home" ? 0 : event.key === "End" ? count - 1 : (index + (event.key === "ArrowRight" ? 1 : -1) + count) % count;
			if (await activateDocumentTab(workspace.tabs[next])) el.documentTabs.querySelector('[data-selected="true"]')?.focus();
		});
		el.documentTabs.append(item);
	}
	revealPanelTab(el.documentTabs);
	if (focused) el.documentTabs.querySelector(`[data-id="${focused}"]`)?.focus({preventScroll: true});
	updateTitleBarRegions();
}

async function commitDocumentView() {
	const owner = documentTab(), content = documentContentKey(state), sessionSeq = state.sessionSeq;
	const active = () => isForegroundDocument(owner) && content === documentContentKey(state) && sessionSeq === state.sessionSeq;
	await waitLightEdit(owner);
	if (!active()) return false;
	const flushed = flushEditorInputs();
	if (flushed && (await flushed === false || !active())) return false;
	if (!await canvasEditor.flushInk() || !active()) return false;
	if (!await canvasEditor.commitNudge() || !active() || !await canvasEditor.commitText() || !active() || !await canvasEditor.commitCrop() || !active()) return false;
	await waitLightEdit(owner);
	return active();
}

function detachDocumentView() {
	const tab = documentTab();
	tableController.cancelDrag();
	if (sealPreview) finishSealPosition(true);
	suspendStampLibrary(tab);
	if (resourceElements.Panel.open) rememberResourceView();
	documentDialogs.suspend(tab);
	clearStampLibraryView();
	releaseMediaPlayers(null, tab);
	if (!credentialRequest?.batch) {
		tab.credentials = credentialRequest;
		credentialRequest = null;
	}
	tab.fontBinding = {...fontBinding};
	tab.attachmentEdit = el.attachmentDialog.attachmentEdit;
	for (const face of state.svgFonts.values()) document.fonts.delete(face);
	tab.worker?.setForeground?.(false);
	window.clearTimeout(wasmRecoveryTimer);
	wasmRecoveryTimer = 0;
	const selection = canvasEditor.selected;
	const selectionIds = selection ? (selection.items || [selection]).map(item => item.id).filter(id => typeof id === "string") : null;
	tab.view = { anchor: state.doc ? pageView.scaleAnchor() : null, navigation: el.navigationTabs.querySelector('[data-selected="true"]'),
		navigationTop: el.navigationContent.scrollTop, metaTop: el.metaPanel.scrollTop, tool: canvasEditor.tool,
		selection: selectionIds?.length ? {index: selection.index, ids: selectionIds} : canvasEditor.pendingSelection,
		search: el.searchInput.value,
		replace: el.replaceInput.value,
		searchOptions: { ...(state.searchOptions || {}) } };
	tab.view.searchStatus = state.searchRunning ? "搜索已暂停" : el.searchStatus.textContent;
	if (state.searchRunning) {
		state.searchController?.abort();
		state.searchController = null;
		cancelSearchRequests(tab);
		state.searchPaused = true;
		state.searchSeq++;
		state.searchRunning = false;
	}
	tab.localFonts = fontManager.localFonts;
	if (state.createImageQueue) {
		state.createImageQueue.observer?.disconnect();
		state.createImageQueue.drag = null;
	}
	tab.status = el.statusText.textContent;
	advanceDocumentSequence();
	state.pageSeq++;
	if (state.scrollFrame) cancelAnimationFrame(state.scrollFrame);
	if (state.thumbnailFrame) cancelAnimationFrame(state.thumbnailFrame);
	if (state.openActionFrame) cancelAnimationFrame(state.openActionFrame);
	if (state.viewerScrollTimer) clearTimeout(state.viewerScrollTimer);
	if (state.thumbScrollTimer) clearTimeout(state.thumbScrollTimer);
	if (state.revealThumbTimer) clearTimeout(state.revealThumbTimer);
	state.scrollFrame = state.thumbnailFrame = state.openActionFrame = 0;
	state.viewerScrollTimer = state.thumbScrollTimer = state.revealThumbTimer = 0;
	state.viewerFastScroll = state.thumbFastScroll = false;
	state.openActionTask = null;
	state.openActionPending = null;
	pageView.stashVisiblePagesForTabSwitch(state);
	pageView.resetPageLoading();
	pageView.detachWindows(state);
	state.pageWindow = null;
	state.thumbnailWindow = null;
	state.visiblePages.clear();
	state.selectedPages.clear();
	state.documentSelection = null;
	cancelPageTouch?.();
	pageView.endPan();
	workspace.resourceView = null;
	for (const player of resourceElements.Viewer.querySelectorAll("audio, video")) player.pause();
	resourceManager.sequence++;
	settings.sequence++;
	fontBinding.sequence++;
	tableController.closeGridPopover();
	selectPicker.close();
	fontPicker.close();
	fontPicker.changing = null;
	sizePicker.close();
	sizePicker.changing = null;
	for (const [input, control] of editorInputs) {
		editorInputs.set(input, { ...control, pending: null, task: null, handled: true });
	}
	canvasEditor.cancelNudge();
	if (state.annotationCreate?.picking) state.annotationCreate.suspended = true;
	canvasEditor.clear();
	canvasEditor.clearPages();
	canvasEditor.setTool("");
}

function attachDocumentTab(tab) {
	copyApplicationPreferences(tab.state);
	workspace.active = tab;
	tab.touched = Date.now();
	state = tab.state;
	el.imageDPI.value = String(state.renderDPI);
	for (const face of state.svgFonts.values()) document.fonts.add(face);
	state.textFontID = undefined;
	resourceManager = tab.resources;
	settings = tab.settings;
	invoicePanel = tab.invoice;
	if (!credentialRequest?.batch) credentialRequest = tab.credentials || null;
	Object.assign(fontBinding, tab.fontBinding || {font: null, choices: [], sequence: fontBinding.sequence + 1});
	wasmWorker = tab.worker;
	wasmWorker?.setForeground?.(true);
	remoteDownload = tab.download || null;
	fontManager.localFonts = tab.localFonts;
	advanceDocumentSequence();
	pageView.syncDetachedPagesOpenSeq(state, state.openSeq);
	if (state.annotationCreate) state.annotationCreate.openSeq = state.openSeq;
	el.attachmentDialog.attachmentEdit = tab.attachmentEdit ? {...tab.attachmentEdit, openSeq: state.openSeq} : null;
	tableController.syncTabOpenSeq(tab);
	el.pageFrame.style.visibility = "";
	clearSearchHighlights();
	clearRegionHighlights();
	for (const shell of el.svgHost.children) {
		const surface = shell._surface || shell.querySelector(":scope > .page-surface");
		if (surface) {
			clearSurfaceOverlays(surface, false);
			surface._page = null;
		}
	}
	el.svgHost.replaceChildren();
	canvasEditor.clearPages();
	pageView.resetViewState();
	el.pageList.replaceChildren();
	outlineList.set(null);
	el.outlineList.replaceChildren();
	annotationList.set(null);
	el.annotationsStatus.textContent = "";
	el.annotationsFilter.value = state.annotationFilter.query;
	el.annotationsKind.replaceChildren(new Option("全部", ""));
	el.searchInput.value = tab.view?.search || "";
	el.replaceInput.value = tab.view?.replace || "";
	state.searchOptions = { caseSensitive: false, wholeWord: false, regex: false, crossLine: false, ...(tab.view?.searchOptions || state.searchOptions || {}) };
	syncSearchOptionButtons();
	el.searchStatus.textContent = tab.view?.searchStatus || "";
	updateSearchActionButton();
	el.searchResults.replaceChildren();
	renderSearchResults();
	el.ofdInput.value = "";
	canvasEditor.pendingSelection = tab.view?.selection || null;
	documentDialogs.setOwner(tab);
	restoreStampLibrary(tab);
	if (el.createPanel.open && state.createImageQueue) renderCreateImages();
	workspace.resourceView = resourceElements.Panel.open ? resourceManager : null;
	pageView.setContinuous(state.continuous);
	pageView.updatePanControl();
	pageView.trimWorkspaceCaches();
	renderDocumentTabs();
	notifyCredentialsAvailable();
}

async function openEmptyDocumentTab() {
	if (workspace.closing) return;
	if (hasPendingCanvasEdit() && !await commitPendingEdit(documentTab())) return;
	if (workspace.closing) return;
	const tab = createDocumentTab();
	workspace.tabs.push(tab);
	if (!await activateDocumentTab(tab) && workspace.active !== tab && workspace.nextTab !== tab) {
		workspace.tabs.splice(workspace.tabs.indexOf(tab), 1);
		await releaseDocumentTab(tab);
		renderDocumentTabs();
	}
}

async function activateDocumentTab(tab, closing = false) {
	if (!tab || tab.closed) return false;
	if (workspace.closing && !closing) return false;
	if (tab === documentTab()) return true;
	if (workspace.switching) { workspace.nextTab = tab; return false; }
	const focused = el.documentTitleBar.contains(document.activeElement);
	workspace.switching = true;
	try {
		try {
			if ((hasPendingCanvasEdit() || !documentTab().busy) && !await commitDocumentView()) return false;
			if (tab.closed || tab === documentTab()) return tab === documentTab();
			detachDocumentView();
			attachDocumentTab(tab);
			if (focused) el.documentTabs.querySelector('[data-selected="true"]')?.focus({preventScroll: true});
		} finally {
			workspace.switching = false;
		}
		await mountDocumentTab(tab);
		return true;
	} catch (error) {
		if (isForegroundDocument(tab)) showError(error, !state.doc);
		return false;
	} finally {
		const next = workspace.nextTab;
		workspace.nextTab = null;
		if (next && next !== workspace.active && !next.closed) queueMicrotask(() => activateDocumentTab(next));
	}
}

async function refreshDocumentTab(tab) {
	tab.refreshPending = true;
	updateWorkspaceDirty();
	if (isForegroundDocument(tab)) {
		advanceDocumentSequence();
		await mountDocumentTab(tab);
	}
}

async function mountDocumentTab(tab) {
	if (!isForegroundDocument(tab)) return;
	const state = tab.state;
	const openSeq = state.openSeq;
	const callWASM = (name, ...args) => callTabWASM(tab, name, ...args);
	if (tab.opening || tab.error) {
		pageView.renderPageList();
		renderOutlines();
		renderMeta();
		setEmpty(tab.error || tab.status);
		setStatus(tab.status);
		setBusy(tab.busy, tab.progress?.text || "", tab.progress?.percent ?? null, tab.status, tab);
		return;
	}
	if (state.doc) {
		const view = tab.view;
		if (state.wasmExited && state.editorInfo) {
			setEmpty("引擎中断，未保存内容无法恢复");
			updateControls();
			setStatus(tab.status);
			setBusy(false);
			return;
		}
		const ownsLoading = tab.loadingSeq !== openSeq;
		if (ownsLoading) tab.loadingSeq = openSeq;
		let completed = false;
		try {
			let configured = false;
			if (tab.compatibilityPending && !state.saving && !state.wasmExited) {
				setBusy(true, "正在同步文档", null, "", tab);
				const sentCompatibility = compatibilitySettings;
				const compatResult = await callWASM("ofdgoSetCompatibility", compatibilityPayload(sentCompatibility));
				if (sameCompatibilitySettings(compatibilitySettings, sentCompatibility)) tab.compatibilityPending = false;
				if (compatResult?.reloaded && compatResult.doc) state.doc = normalizeDocument(compatResult.doc);
				configured = true;
				clearTabPageCaches(state);
				if (tab.print?.context) tab.print.reload(state.doc ? { pageCount: state.doc.pageCount, permissions: state.doc.permissions } : null);
			}
			if (tab.configurePending && !state.wasmExited) {
				setBusy(true, "正在同步文档", null, "", tab);
				state.doc = await callWASM("ofdgoConfigure", await fontManager.files(fontManager.records()), state.renderAnnotations);
				tab.configurePending = false;
				configured = true;
				clearTabPageCaches(state);
			}
			if (!isForegroundDocument(tab) || openSeq !== state.openSeq) return;
			if (tab.refreshPending) {
				state.objectClipboardToken = state.styleClipboard = null;
				state.pageSelection.clear();
				state.pageSelectionAnchor = null;
				state.documentSelection = null;
				canvasEditor.pendingSelection = null;
			}
			const pendingAutoFonts = Boolean(tab.pendingAutoFonts) && (!state.sourceFormat || state.sourceComplete || Boolean(state.editorInfo));
			const restoreAnchor = !tab.initialLoad && !tab.refreshPending && !configured ? (view?.anchor || null) : null;
			await openDocument({ doc: state.wasmExited ? undefined : state.doc, documentIndex: state.doc.documentIndex, versionID: state.doc.documentVersion, pageIndex: state.pageIndex, fitMode: state.fitMode || "free", scale: state.scale,
				skipAutoFonts: !tab.initialLoad && !pendingAutoFonts, keepLocalFonts: !tab.initialLoad && pendingAutoFonts, keepSearch: !tab.refreshPending, keepCache: !tab.refreshPending && !configured, restoreTab: !tab.initialLoad, restoreAnchor, resetScroll: Boolean(tab.initialLoad), openSeq });
			if (!isForegroundDocument(tab) || openSeq !== state.openSeq) return;
			tab.configurePending = false;
			tab.initialLoad = false;
			tab.refreshPending = false;
			if (pendingAutoFonts) tab.pendingAutoFonts = false;
			if (view?.anchor && !restoreAnchor) pageView.restoreScaleAnchor(view.anchor);
			pageView.flushSizeRelayout(state);
			showNavigation(view?.navigation || el.pagesTab);
			el.navigationContent.scrollTop = view?.navigationTop || 0;
			el.metaPanel.scrollTop = view?.metaTop || 0;
			canvasEditor.setTool(view?.tool || "");
			if (state.annotationCreate?.suspended) {
				state.annotationCreate.suspended = false;
				state.annotationCreate.openSeq = state.openSeq;
				if (canvasEditor.tool !== "annotation:watermark") {
					state.annotationCreate.picking = false;
					state.annotationCreate = null;
				}
			}
			completed = true;
		} finally {
			if (ownsLoading && tab.loadingSeq === openSeq) tab.loadingSeq = 0;
			if (!completed && !tab.closed && (openSeq === state.openSeq || !isForegroundDocument(tab)) && !(tab.loadingSeq && tab.loadingSeq === state.openSeq)) {
				const keepBusy = Boolean(tab.opening || tab.editTask || tab.editSwitching || tab.importLoadingSeq || tab.state.exporting);
				setBusy(keepBusy, keepBusy ? tab.progress?.text || "" : "", keepBusy ? tab.progress?.percent ?? null : 0, tab.status, tab);
				if (isForegroundDocument(tab)) updateControls();
			}
		}
	} else {
		pageView.renderPageList();
		renderOutlines();
		renderMeta();
		el.zoomLabel.textContent = "100%";
		setEmpty(STATUS.ready);
	}
	renderFontList();
	updateFontSummary();
	updateControls();
	tab.controlsPending = false;
	setStatus(tab.status);
	setBusy(Boolean(tab.opening || tab.editTask || tab.editSwitching || tab.importLoadingSeq || tab.state.exporting), tab.progress?.text || "", tab.progress?.percent ?? null, tab.status, tab);
	await resumeDocumentPanels(tab);
	if (isForegroundDocument(tab) && state.searchPaused && !tab.busy) searchDocument();
	if (isForegroundDocument(tab) && tab.pendingAutoFonts && !tab.busy) runPendingAutoFonts(tab);
}

async function releaseDocumentTab(tab) {
	if (tab.closed || tab.releasing) return;
	tab.releasing = true;
	releaseCreateImages(tab);
	const clipboard = workspace.objectClipboard;
	if (clipboard?.tab === tab) {
		const prepared = await prepareObjectClipboard(clipboard, tab);
		clipboard.tab = null;
		if (!prepared && workspace.objectClipboard === clipboard) workspace.objectClipboard = null;
	}
	tab.closed = true;
	releaseMediaPlayers(null, tab);
	for (const control of editorInputs.values()) {
		if (control.pending?.tab === tab) { control.pending = null; control.handled = true; }
	}
	tab.print?.destroy();
	tab.print = null;
	releaseStampDraft(tab);
	const openingFiles = tab.opening?.files || null;
	tab.opening?.controller.abort();
	tab.opening = null;
	documentDialogs.release(tab);
	tab.credentials?.resolve(null);
	tab.credentials = null;
	await markWASMExited(tab.state.wasmSeq, null, tab);
	for (const image of tab.state.svgImages.values()) if (!image.native) URL.revokeObjectURL(image.url);
	for (const font of tab.state.svgFonts.values()) document.fonts.delete(font);
	tab.state.svgImages.clear();
	tab.state.svgFonts.clear();
	tab.state.svgFontLoads.clear();
	tab.fontDataCache?.clear();
	tab.fontDataBytes = 0;
	clearTabPageCaches(tab.state);
	tab.state.pageInFlight.clear();
	tab.state.editorViews.clear();
	tab.state.recoveredFonts?.clear();
	tab.state.recoveringFonts?.clear();
	tab.state.signatureDetails?.clear();
	tab.resources.views.clear();
	if (tab.resources.url) URL.revokeObjectURL(tab.resources.url);
	tab.resources.url = null;
	tab.settings.views.clear();
	tab.settings.drafts.clear();
	tab.invoice.views.clear();
	tab.invoice.drafts.clear();
	const nativeResources = [tab.state.ofdBytes, tab.state.pendingSourceRelease, tab.state.saveHandle, tab.state.importFile, openingFiles];
	tab.state.ofdBytes = null;
	tab.state.pendingSourceRelease = null;
	tab.state.sourceFile = null;
	tab.state.sourceHandle = null;
	tab.state.saveHandle = null;
	tab.state.importFile = null;
	await releaseNative(nativeResources, tab);
	tab.state.doc = null;
	tab.localFonts = [];
	tab.view = null;
	tab.fontBinding = null;
	tab.attachmentEdit = null;
}

function updateWorkspaceDirty() {
	if (state.dirty || workspace.tabs.some(tab => tab.state.dirty)) window.addEventListener("beforeunload", warnUnsaved);
	else window.removeEventListener("beforeunload", warnUnsaved);
	renderDocumentTabs();
}

function warnUnsaved(event) {
	event.preventDefault();
	event.returnValue = "";
}

function setDirty(dirty) {
	if (state.dirty === dirty) {
		return;
	}
	state.dirty = dirty;
	updateWorkspaceDirty();
}

function requestConfirmation(message, tab = documentTab()) {
	const sequence = tab?.state.openSeq, scope = tab && documentPanelScope(tab.state);
	const current = () => !tab || isForegroundDocument(tab) && sequence === tab.state.openSeq && scope === documentPanelScope(tab.state);
	const task = confirmationTask.then(async () => {
		if (!current()) return false;
		el.confirmMessage.textContent = message;
		el.confirmPanel.returnValue = "cancel";
		const choice = new Promise(resolve => el.confirmPanel.addEventListener("close", () => resolve(el.confirmPanel.returnValue), { once: true }));
		documentDialogs.showApplication(el.confirmPanel);
		return await choice === "confirm" && current();
	});
	confirmationTask = task.then(() => {}, () => {});
	return task;
}

async function requestCloseAction(title, message, save, tab = documentTab()) {
	const setup = () => {
		el.closeTitle.textContent = title;
		el.closeMessage.textContent = message;
		const saveButton = el.closePanel.querySelector('[value="save"]');
		saveButton.hidden = !save;
		if (save) saveButton.textContent = save;
		el.closePanel.querySelector('[value="discard"]').textContent = save ? "放弃" : "停止并关闭";
		el.closePanel.returnValue = "cancel";
		el.closePanel.inert = false;
	};
	if (!workspace.closing) return documentDialogs.request(el.closePanel, tab, setup);
	setup();
	const choice = new Promise(resolve => el.closePanel.addEventListener("close", () => resolve(el.closePanel.returnValue), { once: true }));
	documentDialogs.showApplication(el.closePanel);
	try {
		return await choice;
	} finally {
		el.closeTitle.textContent = "关闭文档";
		el.closeMessage.textContent = "文档尚未保存";
		el.closePanel.querySelector('[value="save"]').hidden = false;
		el.closePanel.querySelector('[value="discard"]').textContent = "放弃";
		el.closePanel.inert = document.body.hasAttribute("data-busy");
	}
}

async function confirmDocumentClose(tab = documentTab()) {
	const state = tab.state;
	if (isForegroundDocument(tab) && !document.body.hasAttribute("data-busy")) {
		if (canvasEditor.inkQueue?.length || canvasEditor.inkFlushing || canvasEditor.inkFlushPromise) await canvasEditor.flushInk();
		if (canvasEditor.nudge || canvasEditor.nudgeCommit) await canvasEditor.commitNudge();
	}
	await waitLightEdit(tab);
	if (tab.closed) return false;
	const pendingEdit = isForegroundDocument(tab) && hasPendingCanvasEdit(tab);
	if (state.dirty || pendingEdit) {
		const action = await requestCloseAction("关闭文档", "文档尚未保存", state.saveHandle ? "保存" : "另存", tab);
		if (tab.closed || action === "cancel") return false;
		if (action === "save") {
			if (!isForegroundDocument(tab) && !await activateDocumentTab(tab)) return false;
			if (!isForegroundDocument(tab)) return false;
			if (!await exportFile(true, null, "ofd", false)) return false;
			if (state.dirty) return false;
		}
	}
	return !tab.closed && !state.saving;
}

function closeDocument() {
	return closeFile(documentTab(), true);
}

function closeTab(tab) {
	return closeFile(tab, false);
}

async function closeFile(tab = documentTab(), keepTab = false) {
	if (keepTab && workspace.closeDefault) return;
	if (tab.closed || tab.closing || workspace.closing) return;
	if (!keepTab && nativeHost && workspace.tabs.length === 1) return closeWorkspace();
	if (!tab.state.doc && !tab.opening && !tab.error && (keepTab || workspace.tabs.length === 1)) return;
	tab.closing = true;
	if (keepTab) {
		workspace.closeDefault = tab;
		queueMicrotask(() => { if (workspace.closeDefault === tab) workspace.closeDefault = null; });
	}
	try {
		cancelDocumentPreparation(tab);
		if (tab.state.saving && tab.saveCompletion) await tab.saveCompletion;
		if (tab.closed) return;
		if (tab.opening || tab.state.exporting) {
			const action = await requestCloseAction("关闭文档", "文档正在处理，是否取消并关闭？", null, tab);
			if (action !== "discard" || tab.closed) return;
		}
		if (tab === workspace.active && !document.body.hasAttribute("data-busy")) {
			const flushed = flushEditorInputs();
			if (flushed && (await flushed === false || tab.closed || workspace.closing)) return;
			if (canvasEditor.inkQueue?.length || canvasEditor.inkFlushing || canvasEditor.inkFlushPromise) await canvasEditor.flushInk();
			if (canvasEditor.nudge || canvasEditor.nudgeCommit) await canvasEditor.commitNudge();
		}
		await waitLightEdit(tab);
		if (tab.closed || workspace.closing) return;
		if (tab.state.dirty || hasPendingCanvasEdit(tab)) {
			if (tab !== workspace.active && !await activateDocumentTab(tab)) return;
			if (!await confirmDocumentClose(tab) || tab.closed || workspace.closing) return;
		}
		while (workspace.switching) await nextFrame();
		if (tab.closed) return;
		const selected = workspace.active === tab;
		workspace.switching = true;
		const focused = el.documentTitleBar.contains(document.activeElement);
		try {
			const index = workspace.tabs.indexOf(tab);
			if (index < 0) return;
			if (selected) detachDocumentView();
			if (keepTab) {
				const empty = createDocumentTab();
				empty.id = tab.id;
				workspace.tabs[index] = empty;
			} else workspace.tabs.splice(index, 1);
			if (!workspace.tabs.length) workspace.tabs.push(createDocumentTab());
			if (selected) attachDocumentTab(workspace.tabs[Math.min(index, workspace.tabs.length - 1)]);
			workspace.switching = false;
			await releaseDocumentTab(tab);
			if (selected && workspace.active !== tab) await mountDocumentTab(documentTab());
			updateWorkspaceDirty();
			if (selected && focused) el.documentTabs.querySelector('[data-selected="true"]')?.focus({preventScroll: true});
			return true;
		} finally {
			workspace.switching = false;
		}
	} finally {
		tab.closing = false;
		if (workspace.closeDefault === tab) workspace.closeDefault = null;
	}
}

function setEditorInfo(doc) {
	state.editorInfo = { revision: doc.revision, canUndo: doc.canUndo, canRedo: doc.canRedo,
		pageCapabilities: doc.pageCapabilities, editWarnings: doc.editWarnings || [] };
	setDirty(state.encryptionDirty || doc.revision !== state.savedRevision);
}

async function openVersionManagement() {
	if (!state.doc || !state.ready || state.exporting || document.body.hasAttribute("data-busy")) return;
	const scope = documentPanelScope(state);
	const cached = state.versionManagement;
	if (cached?.entries && !cached.failed && !cached.loading && cached.scope === scope) {
		cached.id = state.doc.documentVersion || "";
		if (!cached.entries.some(entry => entry.id === cached.id)) cached.id = cached.entries[0]?.id || "";
		cached.status = "";
		el.versionPanel.showModal();
		renderVersionManagement(true);
		return;
	}
	state.versionManagement = { id: state.doc.documentVersion || "", entries: null, loading: false, failed: false };
	el.versionList.replaceChildren();
	el.versionName.value = "";
	el.versionPanel.showModal();
	await refreshVersionManagement(true);
}

async function refreshVersionManagement(focus = false, tab = documentTab()) {
	const state = tab.state, manager = state.versionManagement;
	if (!manager || manager.loading || tab.closed || isForegroundDocument(tab) && !el.versionPanel.open) return;
	const scope = documentPanelScope(state), openSeq = state.openSeq, view = tab.view;
	const current = () => scope === documentPanelScope(state) && (openSeq === state.openSeq || view !== tab.view);
	manager.loading = true;
	manager.failed = false;
	manager.status = "正在读取版本";
	if (isForegroundDocument(tab)) {
		el.versionStatus.textContent = manager.status;
		updateVersionControls();
	}
	try {
		const entries = await callTabWASM(tab, "ofdgoDocumentVersions");
		if (tab.closed || tab.state !== state || state.versionManagement !== manager || !current()) return;
		manager.entries = entries;
		manager.scope = scope;
		manager.status = "";
		manager.renderPending = true;
		if (!entries.some(entry => entry.id === manager.id)) manager.id = state.doc.documentVersion || "";
	} catch (err) {
		if (tab.closed || tab.state !== state || state.versionManagement !== manager || !current()) return;
		manager.scope = scope;
		manager.failed = true;
		manager.status = err.message;
		manager.renderPending = true;
	} finally {
		manager.loading = false;
		if (!tab.closed && tab.state === state && state.versionManagement === manager && isForegroundDocument(tab) && el.versionPanel.open) {
			if (!current()) await refreshVersionManagement(focus, tab);
			else renderVersionManagement(focus);
		}
	}
}

function renderVersionManagement(focus = false) {
	const manager = state.versionManagement;
	if (!manager) return;
	el.versionStatus.textContent = manager.status || "";
	if (manager.entries) {
		el.versionList.replaceChildren(...manager.entries.map(entry => {
			const button = document.createElement("button");
			button.type = "button";
			button.className = "document-entry";
			button.setAttribute("data-current", String(entry.id === (state.doc.documentVersion || "")));
			button.setAttribute("data-selected", String(entry.id === manager.id));
			button.tabIndex = entry.id === manager.id ? 0 : -1;
			const name = document.createElement("span"), marker = document.createElement("span");
			name.className = "document-name";
			name.textContent = entry.id ? entry.name || `版本 ${entry.index}` : "主文档";
			marker.className = "document-pages";
			marker.textContent = entry.default ? "默认" : "";
			button.title = name.textContent;
			button.append(name, marker);
			button.addEventListener("click", () => selectManagedVersion(entry.id));
			return button;
		}));
		const index = manager.entries.findIndex(entry => entry.id === manager.id);
		el.versionName.value = manager.entries[index]?.name || "";
		if (focus) el.versionList.children[index]?.focus();
	}
	manager.renderPending = false;
	updateVersionControls();
}

function selectManagedVersion(id, focus = false) {
	const manager = state.versionManagement;
	if (!manager || manager.loading || document.body.hasAttribute("data-busy")) return;
	const index = manager.entries?.findIndex(entry => entry.id === id) ?? -1;
	if (index < 0) return;
	manager.id = id;
	el.versionName.value = manager.entries[index].name;
	Array.from(el.versionList.children).forEach((button, position) => {
		button.setAttribute("data-selected", String(position === index));
		button.tabIndex = position === index ? 0 : -1;
	});
	updateVersionControls();
	if (focus) el.versionList.children[index]?.focus();
}

async function changeVersion(action) {
	const tab = documentTab(), state = tab.state;
	if (state.saving) return;
	const manager = state.versionManagement;
	if (!state.ready || state.exporting || !state.editing && action !== "select" || !manager?.entries || manager.loading || manager.failed || document.body.hasAttribute("data-busy")) return;
	const entry = manager.entries.find(entry => entry.id === manager.id);
	if (!entry) return;
	if (!state.editing) {
		if (await switchReadingVersion(entry.id) && !tab.closed && state.versionManagement === manager) {
			manager.id = state.doc.documentVersion || "";
			await refreshVersionManagement(true, tab);
		}
		return;
	}
	const ofdProtected = Boolean(state.doc?.ofdSignatureProtected);
	if (action === "delete") {
		if (!entry.id) return;
		const message = ofdProtected ? `删除版本“${entry.name || entry.index}”将修改受签名保护的 OFD.xml 入口并导致对应签名失效，是否继续？` : `删除版本“${entry.name || entry.index}”？`;
		if (!await requestConfirmation(message)) return;
	} else if (ofdProtected && action !== "select") {
		const labels = { add: "新增版本", rename: "重命名版本", default: "设置默认版本" };
		const label = labels[action] || "修改版本";
		if (!await requestConfirmation(`${label}将修改受签名保护的 OFD.xml 入口并导致对应签名失效，是否继续？`)) return;
	}
	el.versionStatus.textContent = "正在处理版本";
	if (await changeDocument("ofdgoChangeVersion", null, action, entry.id, el.versionName.value.trim())) {
		if (tab.closed || state.versionManagement !== manager) return;
		if (action === "add" || action === "select") manager.id = state.doc.documentVersion || "";
		await refreshVersionManagement(true, tab);
	}
}

async function switchReadingVersion(id) {
	const tab = documentTab(), state = tab.state;
	if (state.saving) return;
	if (!state.doc || state.editing || !state.ready || state.exporting || document.body.hasAttribute("data-busy")) return;
	if (id === (state.doc.documentVersion || "")) return true;
	const originalDocument = state.doc;
	const view = tab.view;
	let openSeq = state.openSeq;
	tab.editTask = true;
	setBusy(true, "正在切换版本", null, "", tab);
	try {
		const doc = await callTabWASM(tab, "ofdgoSelectVersion", id);
		if (tab.closed || tab.state !== state || state.doc !== originalDocument || openSeq !== state.openSeq && view === tab.view) return;
		openSeq = state.openSeq = state.sessionSeq = workspace.sequence = Math.max(workspace.sequence, state.openSeq) + 1;
		state.objectClipboardToken = state.styleClipboard = null;
		delete state.textDefaults.fontChoice;
		if (state.editorInfo) state.editorSyncPending = true;
		state.doc = doc;
		if (!isForegroundDocument(tab)) {
			clearTabPageCaches(state);
			state.pageIndex = 0;
			tab.view = null;
			tab.pendingAutoFonts = true;
			await refreshDocumentTab(tab);
			return true;
		}
		releaseMediaPlayers(null, tab);
		canvasEditor.clear();
		canvasEditor.clearPages();
		canvasEditor.setTool("");
		updateTextFonts(null, true);
		await openDocument({ doc, openSeq, keepLocalFonts: true, resetScroll: true, clearSelection: true,
			fitMode: state.fitMode, scale: state.scale, activateActions: true });
		return true;
	} catch (error) {
		if (!tab.closed && tab.state === state) {
			if (state.versionManagement) { state.versionManagement.status = error.message; state.versionManagement.renderPending = true; }
			if (isForegroundDocument(tab)) el.versionStatus.textContent = error.message;
		}
	} finally {
		tab.editTask = false;
		setBusy(false, "", 0, "", tab);
	}
}

function updateVersionControls() {
	const manager = state.versionManagement, busy = document.body.hasAttribute("data-busy");
	const disabled = !state.doc || !state.ready || state.exporting || state.saving || busy;
	const title = state.editing ? "版本管理" : "版本浏览";
	el.versionManageButton.hidden = !state.editing && !(state.doc?.versionCount > 0);
	el.versionTitle.textContent = title;
	el.versionManageButton.disabled = disabled;
	const notices = [];
	if (state.editing && state.doc?.ofdSignatureProtected) notices.push("当前文档的 OFD.xml 入口受签名保护，新增、改名、删除或设默认版本将修改入口并使对应签名失效");
	if (state.editing && state.editorInfo?.editWarnings?.length) notices.push(...state.editorInfo.editWarnings);
	el.versionNotice.textContent = notices.join(" · ");
	el.versionNotice.hidden = !el.versionNotice.textContent;
	el.versionNameRow.hidden = !state.editing;
	el.versionActions.classList.toggle("version-readonly", !state.editing);
	for (const button of [el.versionAdd, el.versionRename, el.versionDelete, el.versionDefault]) button.hidden = !state.editing;
	const entry = manager?.entries?.find(entry => entry.id === manager.id);
	const unavailable = disabled || !entry || Boolean(manager?.loading || manager?.failed);
	el.versionList.inert = busy || Boolean(manager?.loading);
	el.versionName.disabled = el.versionAdd.disabled = unavailable || !state.editing;
	el.versionRename.disabled = unavailable || !state.editing || !entry?.id || el.versionName.value.trim() === entry.name;
	el.versionDelete.disabled = unavailable || !state.editing || !entry?.id || manager.entries.length < 2;
	el.versionDefault.disabled = unavailable || !state.editing || Boolean(entry?.default);
	el.versionSelect.disabled = unavailable || entry?.id === (state.doc?.documentVersion || "");
	el.versionExport.disabled = unavailable || !entry?.id;
}

async function exportManagedVersion() {
	const tab = documentTab(), state = tab.state;
	const manager = state.versionManagement;
	const entry = manager?.entries?.find(item => item.id === manager.id);
	if (!entry?.id || !state.ready || state.exporting || manager.loading || manager.failed || document.body.hasAttribute("data-busy")) return;
	if (state.doc.signatureCount && !await requestConfirmation("版本副本可能使原签名失效，是否继续？")) return;
	const originalDocument = state.doc, wasmSeq = state.wasmSeq;
	const name = `${baseFileName()}_${entry.name || `版本${entry.index}`}`.replace(/[\\/:*?"<>|\u0000-\u001f]/g, "_") + ".ofd";
	state.exporting = true;
	setBusy(true, "正在另存版本", null, "", tab);
	manager.status = el.versionStatus.textContent = "正在另存版本";
	let file = null;
	try {
		file = nativeHost || window.showSaveFilePicker ? await saveFilePicker({suggestedName: name, types: [{description: "OFD", accept: {"application/ofd": [".ofd"]}}]}) : null;
		if (tab.closed || tab.state !== state || state.doc !== originalDocument || wasmSeq !== state.wasmSeq) return;
		await detachOverwrittenSources(file);
		if (tab.closed || tab.state !== state || state.doc !== originalDocument || wasmSeq !== state.wasmSeq) return;
		const result = await callTabWASM(tab, "ofdgoExportVersion", entry.id, compressionOptions(el.outputCompression.value), file);
		if (tab.closed || tab.state !== state || wasmSeq !== state.wasmSeq) return;
		if (result.blob) {
			if (isForegroundDocument(tab)) downloadBytes(result.blob, result.mime, name);
			else tab.versionDownload = {blob: result.blob, mime: result.mime, name};
		}
		manager.status = `已另存（${formatBytes(result.size)}）`;
		manager.renderPending = true;
		if (isForegroundDocument(tab) && state.versionManagement === manager) el.versionStatus.textContent = manager.status;
	} catch (error) {
		if (!tab.closed && tab.state === state && wasmSeq === state.wasmSeq) {
			manager.status = error.name === "AbortError" ? "另存已取消" : error.message;
			manager.renderPending = true;
			if (isForegroundDocument(tab) && state.versionManagement === manager) el.versionStatus.textContent = manager.status;
		}
	} finally {
		await releaseNative(file);
		state.exporting = false;
		state.exportRequestID = 0;
		setBusy(false, "", 0, "", tab);
		if (isForegroundDocument(tab)) { el.cancelExportButton.hidden = true; updateControls(); }
	}
}

function managedDocumentIndex() {
	return state.documentManagement?.index ?? state.doc?.documentIndex ?? 0;
}

function documentEntryKey(entry) {
	return JSON.stringify([entry?.root, entry?.id]);
}

function documentContentKey(state) {
	const index = state.doc?.documentIndex || 0;
	return JSON.stringify([state.wasmSeq, index, documentEntryKey(state.doc?.documents?.[index]), state.doc?.documentVersion || ""]);
}

async function openDocumentManagement() {
	if (!state.editing || !state.ready || state.exporting || document.body.hasAttribute("data-busy")) return;
	const index = state.doc.documentIndex || 0;
	const scope = documentPanelScope(state);
	const cached = state.documentManagement;
	if (cached?.entries && !cached.failed && !cached.loading && cached.scope === scope) {
		cached.index = Math.min(index, Math.max(0, cached.entries.length - 1));
		cached.key = documentEntryKey(cached.entries[cached.index] || state.doc.documents[index]);
		cached.status = "";
		renderDocumentManagement();
		el.documentPanel.showModal();
		el.documentList.children[cached.index]?.focus();
		return;
	}
	state.documentManagement = { index, key: documentEntryKey(state.doc.documents[index]), entries: null, loading: false, failed: false };
	renderDocumentManagement();
	el.documentPanel.showModal();
	await refreshDocumentManagement(true);
}

async function refreshDocumentManagement(focus = false, tab = documentTab()) {
	const state = tab.state, manager = state.documentManagement;
	if (!manager || manager.loading || tab.closed || isForegroundDocument(tab) && !el.documentPanel.open) return;
	const scope = documentPanelScope(state), openSeq = state.openSeq, view = tab.view;
	const current = () => scope === documentPanelScope(state) && (openSeq === state.openSeq || view !== tab.view);
	manager.loading = true;
	manager.failed = false;
	manager.status = "正在读取文档";
	if (isForegroundDocument(tab)) {
		el.documentStatus.textContent = manager.status;
		updateDocumentControls();
	}
	try {
		const entries = await callTabWASM(tab, "ofdgoPackageDocuments");
		if (tab.closed || tab.state !== state || state.documentManagement !== manager || !current()) return;
		const index = entries.findIndex(entry => documentEntryKey(entry) === manager.key);
		manager.index = index < 0 ? Math.min(manager.index, entries.length - 1) : index;
		manager.entries = entries;
		manager.key = documentEntryKey(entries[manager.index]);
		manager.scope = scope;
		manager.status = "";
		manager.renderPending = true;
	} catch (error) {
		if (!tab.closed && tab.state === state && state.documentManagement === manager && current()) {
			manager.scope = scope;
			manager.failed = true;
			manager.status = error.message;
			manager.renderPending = true;
		}
	} finally {
		manager.loading = false;
		if (!tab.closed && tab.state === state && state.documentManagement === manager && isForegroundDocument(tab) && el.documentPanel.open) {
			if (!current()) await refreshDocumentManagement(focus, tab);
			else {
				renderDocumentManagement();
				if (focus) el.documentList.children[manager.index]?.focus();
			}
		}
	}
}

function renderDocumentManagement() {
	const manager = state.documentManagement;
	if (!manager) return;
	el.documentStatus.textContent = manager.status || "";
	manager.renderPending = false;
	const entries = manager.entries || state.doc.documents;
	el.documentList.replaceChildren(...entries.map(entry => {
		const button = document.createElement("button");
		button.type = "button";
		button.className = "document-entry";
		button.setAttribute("data-selected", String(entry.index === manager.index));
		button.tabIndex = entry.index === manager.index ? 0 : -1;
		const name = document.createElement("span");
		name.className = "document-name";
		name.textContent = `${entry.index + 1} · ${entry.title || "未命名"}`;
		button.title = name.textContent;
		const pages = document.createElement("span");
		pages.className = "document-pages";
		const count = entry.pageCount ?? (entry.index === state.doc.documentIndex ? state.doc.pageCount : null);
		pages.textContent = count === null ? "-" : `${count}页`;
		button.append(name, pages);
		button.addEventListener("click", () => selectManagedDocument(entry.index));
		return button;
	}));
	updateDocumentControls();
}

function selectManagedDocument(index, focus = false) {
	const manager = state.documentManagement;
	if (!manager || manager.loading || document.body.hasAttribute("data-busy") || index < 0 || index >= state.doc.documents.length) return;
	manager.index = index;
	manager.key = documentEntryKey(state.doc.documents[index]);
	for (const [i, button] of [...el.documentList.children].entries()) {
		button.setAttribute("data-selected", String(i === index));
		button.tabIndex = i === index ? 0 : -1;
	}
	updateDocumentControls();
	if (focus) el.documentList.children[index]?.focus();
}

async function switchDocument(index) {
	const tab = documentTab(), state = tab.state;
	if (state.saving) return;
	if (!state.doc || document.body.hasAttribute("data-busy") || state.exporting || formDialogOpen()) return;
	const previous = state.doc.documentIndex || 0;
	if (index === previous) return;
	const content = documentContentKey(state);
	const current = () => isForegroundDocument(tab) && content === documentContentKey(state) && !document.body.hasAttribute("data-busy");
	const flushed = flushEditorInputs();
	if (flushed && (await flushed === false || !current()) || !await canvasEditor.flushInk() || !current() || !await canvasEditor.commitNudge() || !current() || !await canvasEditor.commitText() || !current() || !await canvasEditor.commitCrop() || !current()) {
		if (isForegroundDocument(tab)) {
			el.documentSelect.value = String(previous);
			el.documentSelect.title = el.documentSelect.selectedOptions[0]?.title || "切换文档";
		}
		return;
	}
	await waitLightEdit(tab);
	if (!current()) return;
	let openSeq = state.openSeq;
	const originalDocument = state.doc;
	const source = state.ofdBytes;
	let adopted = false;
	tab.editTask = true;
	setBusy(true, "正在切换文档", null, "", tab);
	try {
		const prevRevision = state.editorInfo?.revision;
		const doc = await callTabWASM(tab, "ofdgoSelectDocument", index, state.editing);
		if (tab.closed || tab.state !== state || state.doc !== originalDocument) return;
		openSeq = state.openSeq = state.sessionSeq = workspace.sequence = Math.max(workspace.sequence, state.openSeq) + 1;
		if (!state.editing) state.editorViews.clear();
		state.recoveredFonts?.clear();
		state.recoveringFonts?.clear();
		state.fontDirty = false;
		state.objectClipboardToken = state.styleClipboard = null;
		delete state.textDefaults.fontChoice;
		if (state.editorInfo) {
			if (state.editing) {
				adopted = true;
				state.editorSyncPending = false;
				state.ofdBytes = null;
				if (prevRevision === state.savedRevision) {
					state.savedRevision = doc.revision;
					state.editorViews.set(doc.revision, { reading: true });
				}
				state.editorInfo = {revision: doc.revision, canUndo: doc.canUndo, canRedo: doc.canRedo,
					pageCapabilities: doc.pageCapabilities, editWarnings: doc.editWarnings || []};
				state.dirty = state.encryptionDirty || doc.revision !== state.savedRevision;
				updateWorkspaceDirty();
			} else {
				state.editorSyncPending = true;
			}
		}
		state.doc = doc;
		if (!isForegroundDocument(tab)) {
			clearTabPageCaches(state);
			state.pageIndex = 0;
			tab.view = null;
			tab.pendingAutoFonts = true;
			await refreshDocumentTab(tab);
			return;
		}
		releaseMediaPlayers(null, tab);
		canvasEditor.clear();
		canvasEditor.clearPages();
		canvasEditor.setTool("");
		updateTextFonts(null, true);
		await openDocument({ doc, openSeq, keepLocalFonts: true, resetScroll: true, clearSelection: true, fitMode: state.fitMode, scale: state.scale, activateActions: true });
	} catch (error) {
		if (!tab.closed && tab.state === state && state.doc === originalDocument) {
			tab.status = error.message;
			if (state.documentManagement) { state.documentManagement.status = error.message; state.documentManagement.renderPending = true; }
		}
		if (isForegroundDocument(tab) && openSeq === state.openSeq) {
			el.documentSelect.value = String(previous);
			el.documentSelect.title = el.documentSelect.selectedOptions[0]?.title || "切换文档";
			showError(error, false);
		}
	} finally {
		if (nativeHost && adopted) await releaseNative(source);
		tab.editTask = false;
		setBusy(false, "", 0, "", tab);
	}
}

function editorLocation() {
	const pending = canvasEditor.pendingSelection;
	const index = pending?.index ?? canvasEditor.selected?.index ?? state.pageIndex;
	return { page: state.doc.pages[index].id, ids: (pending?.ids || canvasEditor.items().map(item => item.id)).filter(id => typeof id === "string") };
}

function rememberEditorView(before, revision) {
	for (const key of state.editorViews.keys()) {
		if (key > revision) state.editorViews.delete(key);
	}
	state.editorViews.set(state.editorInfo.revision, { before, after: editorLocation() });
	if (state.editorViews.size > 100) state.editorViews.delete(state.editorViews.keys().next().value);
}

function pageCan(capability, index = state.pageIndex) {
	const bit = { insert: 1, copy: 2, delete: 4, move: 8, resize: 16 }[capability];
	return Boolean(state.editorInfo?.pageCapabilities?.[index] & bit);
}

function cancelEditorEntryPendingReads(tab) {
	if (!tab || tab.closed) return;
	const targetState = tab.state;
	const viewportPages = new Set([targetState.pageIndex, ...pageView.inViewportPages(targetState)]);
	const pairIdx = pageView.pairPageIndex(targetState.pageIndex);
	if (pairIdx >= 0) viewportPages.add(pairIdx);
	for (const [id, request] of [...wasmRequests]) {
		if (request.tab !== tab) continue;
		if (request.name === "ofdgoPageText" || request.name === "ofdgoDocumentInfo" || request.name === "ofdgoLoadSource") {
			cancelOperation(id);
			continue;
		}
		if (request.name === "ofdgoRenderPage") {
			cancelOperation(id);
		}
	}
	if (isForegroundDocument(tab)) pageView.cancelBackgroundPageTasks();
	for (const [key, task] of [...targetState.pageInFlight]) {
		if (task.preview || !viewportPages.has(task.index)) pageView.cancelPageTask(task);
	}
}

function defaultLiteCapabilities(raw) {
	const type = raw?.type || "";
	const isSig = type === "Signature";
	return {
		move: !isSig,
		transform: !isSig,
		arrange: !isSig,
		copy: !isSig,
		delete: !isSig,
		update: !isSig,
		order: !isSig,
		paint: type === "PathObject" || type === "TextObject",
		textContent: type === "TextObject",
		rewriteText: type === "TextObject",
		replaceFont: type === "TextObject",
		reflow: type === "TextObject",
		replaceImage: type === "ImageObject",
		cropImage: type === "ImageObject",
		table: type === "TableObject",
		children: type === "CompositeObject",
	};
}

function normalizeLiteObject(raw, fallbackOrder = 0) {
	if (!raw || typeof raw !== "object") return raw;
	const box = raw.box;
	const x = raw.x ?? box?.x ?? 0;
	const y = raw.y ?? box?.y ?? 0;
	const width = raw.width ?? raw.w ?? box?.w ?? box?.width ?? 0;
	const height = raw.height ?? raw.h ?? box?.h ?? box?.height ?? 0;
	const isLite = raw.lite === true || !raw.capabilities;
	return {
		...raw,
		x,
		y,
		width,
		height,
		order: raw.order ?? fallbackOrder,
		lite: isLite,
		capabilities: raw.capabilities || defaultLiteCapabilities(raw),
	};
}

async function loadPageObjects(tab, page, index, options = {}) {
	if (!tab || tab.closed || !page || tab.pageObjectsUnsupported) return false;
	const targetState = tab.state;
	if (!targetState.editing || !targetState.editorInfo) return false;
	const openSeq = targetState.openSeq;
	const revision = targetState.editorInfo.revision;
	try {
		const res = await callTabWASM(tab, "ofdgoPageObjects", index, true, wasmCallOptions({
			priority: typeof options.priority === "number" ? options.priority : 1,
			signal: options.signal,
		}));
		if (tab.closed || targetState.openSeq !== openSeq || !targetState.editing || targetState.editorInfo?.revision !== revision) return false;
		const list = Array.isArray(res) ? res : (Array.isArray(res?.objects) ? res.objects : null);
		if (!list) return false;
		const isLite = res?.lite === true || list.some(item => item?.lite === true || !item?.capabilities);
		page.objects = isLite ? list.map((item, i) => normalizeLiteObject(item, i)) : list;
		page.liteObjects = isLite;
		page.hasEditorObjects = true;
		page.revision = revision;
		return true;
	} catch (err) {
		if (err?.name === "AbortError") return false;
		if (/unknown method|not supported|unsupported/i.test(String(err?.message || ""))) {
			tab.pageObjectsUnsupported = true;
		}
		return false;
	}
}

let hoverDetailTimer = 0;

function scheduleHoverObjectDetail(item) {
	if (hoverDetailTimer) {
		clearTimeout(hoverDetailTimer);
		hoverDetailTimer = 0;
	}
	if (!item || !item.lite || item.items) return;
	const tab = documentTab(), targetState = tab.state;
	const openSeq = targetState.openSeq, revision = targetState.editorInfo?.revision;
	hoverDetailTimer = setTimeout(() => {
		hoverDetailTimer = 0;
		if (!isForegroundDocument(tab) || targetState.openSeq !== openSeq || !targetState.editing || targetState.editorInfo?.revision !== revision) return;
		if (canvasEditor.hovered !== item || !item.lite) return;
		void ensureObjectDetails(tab, item.index, [item], { priority: 2 });
	}, 60);
}

async function ensureObjectDetails(tab, pageIndex, itemsOrIds, options = {}) {
	if (!tab || tab.closed || !itemsOrIds?.length) return [];
	const targetState = tab.state;
	if (!targetState.editing || !targetState.editorInfo) return [];
	const rawIds = [];
	const seen = new Set();
	for (let i = 0; i < itemsOrIds.length; i++) {
		const entry = itemsOrIds[i];
		const isObj = entry && typeof entry === "object";
		const id = isObj ? entry.id : entry;
		if (typeof id !== "string" || !id || seen.has(id)) continue;
		if (isObj && !entry.lite) continue;
		seen.add(id);
		rawIds.push(id);
	}
	if (!rawIds.length) return [];
	if (tab.objectDetailUnsupported) {
		for (let i = 0; i < rawIds.length; i++) {
			const live = canvasEditor.pageItem(pageIndex, rawIds[i]);
			if (live) live.lite = false;
		}
		return [];
	}
	const openSeq = targetState.openSeq;
	const revision = targetState.editorInfo.revision;
	tab.objectDetailInFlight ||= new Map();
	const pending = [];
	const toFetch = [];
	for (let i = 0; i < rawIds.length; i++) {
		const id = rawIds[i];
		const key = `${openSeq}:${revision}:${pageIndex}:${id}`;
		const existing = tab.objectDetailInFlight.get(key);
		if (existing) pending.push(existing);
		else toFetch.push({ id, key });
	}
	if (toFetch.length) {
		const idsArg = toFetch.length === 1 ? toFetch[0].id : toFetch.map(entry => entry.id);
		const req = (async () => {
			try {
				const res = await callTabWASM(tab, "ofdgoObjectDetail", pageIndex, idsArg, wasmCallOptions({
					priority: typeof options.priority === "number" ? options.priority : 1,
					signal: options.signal,
				}));
				if (tab.closed || targetState.openSeq !== openSeq || !targetState.editing || targetState.editorInfo?.revision !== revision) return [];
				const details = Array.isArray(res?.objects) ? res.objects : Array.isArray(res) ? res : (res && typeof res === "object" && res.id ? [res] : []);
				const page = targetState.pageCache.get(pageIndex);
				let updatedSelected = false;
				for (let i = 0; i < details.length; i++) {
					const rawDetail = details[i];
					if (!rawDetail || typeof rawDetail.id !== "string") continue;
					const detail = normalizeLiteObject(rawDetail, rawDetail.order ?? 0);
					detail.lite = false;
					if (page?.objects) {
						const idx = page.objects.findIndex(obj => obj.id === detail.id);
						if (idx >= 0) page.objects[idx] = { ...page.objects[idx], ...detail, lite: false };
					}
					if (isForegroundDocument(tab)) {
						const hydrated = canvasEditor.hydrateObjectDetail(pageIndex, detail);
						if (hydrated && canvasEditor.isSelectedItem(hydrated)) updatedSelected = true;
					}
				}
				if (updatedSelected && isForegroundDocument(tab)) {
					updateObjectControls(canvasEditor.selected, true);
					const reason = objectEditReason(canvasEditor.selected);
					if (reason && targetState.doc && !document.body.hasAttribute("data-busy")) setStatus(reason);
				}
				return details;
			} catch (err) {
				if (err?.name === "AbortError") return [];
				if (/unknown method|not supported|unsupported/i.test(String(err?.message || ""))) {
					tab.objectDetailUnsupported = true;
					for (let i = 0; i < toFetch.length; i++) {
						const live = canvasEditor.pageItem(pageIndex, toFetch[i].id);
						if (live) live.lite = false;
					}
				}
				return [];
			} finally {
				for (let i = 0; i < toFetch.length; i++) {
					if (tab.objectDetailInFlight.get(toFetch[i].key) === req) tab.objectDetailInFlight.delete(toFetch[i].key);
				}
			}
		})();
		for (let i = 0; i < toFetch.length; i++) tab.objectDetailInFlight.set(toFetch[i].key, req);
		pending.push(req);
	}
	const results = await Promise.all(pending);
	return results.flat();
}

function syncThumbnailEditingState() {
	const view = state.thumbnailWindow;
	if (!state.editing) {
		state.pageSelection.clear();
		state.pageMultiSelect = false;
		state.pageSelectionAnchor = null;
	} else if (state.doc && state.pageSelection.size) {
		for (const id of [...state.pageSelection]) {
			if (pageIndexByID(state.doc.pages, id) < 0) state.pageSelection.delete(id);
		}
	}
	if (view?.nodes?.size) {
		for (const [idx, button] of view.nodes) {
			if (state.editing) {
				const id = pageIDAt(state.doc, idx);
				button.setAttribute("data-pressed", String(state.pageSelection.has(id)));
				if (pageCan("move", idx) && !button.querySelector(":scope > .thumb-grip")) {
					enablePageDrag(button, idx);
				}
			} else {
				button.removeAttribute("data-pressed");
				button.querySelector(":scope > .thumb-grip")?.remove();
			}
		}
	}
	syncPageSelection();
	pageView.updatePageListCurrent(true);
}

function scheduleBackgroundTextFont(tab) {
	if (!tab || tab.closed || !tab.state.editing || tab.state.textFontInitialized || tab.state.textFontInitializing) return;
	const wasmSeq = tab.state.wasmSeq;
	const run = () => {
		if (tab.closed || tab.state.wasmSeq !== wasmSeq || !tab.state.editing || tab.state.textFontInitialized) return;
		void initializeTextFont(tab).catch(() => {});
	};
	if (typeof requestIdleCallback === "function") requestIdleCallback(run, { timeout: 600 });
	else setTimeout(run, 120);
}

function canReusePageFlowForEdit(oldDoc, newDoc) {
	if (!oldDoc || !newDoc || !state.pageWindow) return false;
	const count = oldDoc.pageCount || 0;
	if (count !== (newDoc.pageCount || 0) || count < 1) return false;
	for (const idx of state.pageWindow.nodes.keys()) {
		const a = oldDoc.pages?.[idx], b = newDoc.pages?.[idx];
		if (!a || !b) return false;
		if (Math.abs((a.width || 0) - (b.width || 0)) > 0.05 || Math.abs((a.height || 0) - (b.height || 0)) > 0.05) return false;
	}
	return true;
}

async function mountVisibleEditObjectsInPlace(tab, openSeq) {
	const targetState = tab.state;
	const revision = targetState.editorInfo?.revision ?? null;
	const viewportSet = new Set([targetState.pageIndex, ...pageView.inViewportPages(targetState)]);
	const pairIdx = pageView.pairPageIndex(targetState.pageIndex);
	if (pairIdx >= 0) viewportSet.add(pairIdx);
	const targets = [];
	if (targetState.pageWindow?.nodes?.size) {
		for (const [pageIdx, shell] of targetState.pageWindow.nodes) {
			if (!shell.classList.contains("rendered")) {
				if (viewportSet.has(pageIdx)) {
					pageView.renderFlowPage(pageIdx, { openSeq, priority: pageIdx === targetState.pageIndex ? 0 : 1 });
				}
				continue;
			}
			const surface = shell._surface || shell.querySelector(":scope > .page-surface");
			const page = targetState.pageCache.get(pageIdx);
			if (!surface || !page || page.previewOnly) {
				if (viewportSet.has(pageIdx)) {
					pageView.renderFlowPage(pageIdx, { openSeq, priority: pageIdx === targetState.pageIndex ? 0 : 1 });
				}
				continue;
			}
			targets.push({ pageIdx, surface, page, inViewport: viewportSet.has(pageIdx) });
		}
	}
	targets.sort((a, b) => Number(b.inViewport) - Number(a.inViewport) || Math.abs(a.pageIdx - targetState.pageIndex) - Math.abs(b.pageIdx - targetState.pageIndex));
	let needFallback = false;
	for (let i = 0; i < targets.length; i++) {
		if (!isForegroundDocument(tab) || openSeq !== targetState.openSeq || !targetState.editing) return false;
		const { pageIdx, surface, page, inViewport } = targets[i];
		if (Array.isArray(page.objects) && page.hasEditorObjects && page.revision === revision) {
			mountEditorObjects(pageIdx, page, surface);
			continue;
		}
		if (inViewport) {
			const ok = await loadPageObjects(tab, page, pageIdx, { priority: pageIdx === targetState.pageIndex ? 0 : 1 });
			if (!isForegroundDocument(tab) || openSeq !== targetState.openSeq || !targetState.editing) return false;
			if (ok && surface.isConnected) {
				mountEditorObjects(pageIdx, page, surface);
			} else if (!ok) {
				needFallback = true;
			}
		} else {
			void loadPageObjects(tab, page, pageIdx, { priority: 3 }).then(ok => {
				if (ok && isForegroundDocument(tab) && openSeq === targetState.openSeq && targetState.editing && surface.isConnected) {
					mountEditorObjects(pageIdx, page, surface);
				}
			});
		}
	}
	return !needFallback;
}

async function toggleEditor() {
	const tab = documentTab(), state = tab.state;
	const callWASM = (name, ...args) => callTabWASM(tab, name, ...args);
	if (!state.doc || !state.ready || tab.editPreparing || tab.editSwitching || document.body.hasAttribute("data-busy") || formDialogOpen()) return;
	if (state.editorInfo && (state.editing || !state.editorSyncPending)) {
		tab.editPreparing = true;
		let busy = false;
		let openSeq = state.openSeq;
		try {
			const wasmSeq = state.wasmSeq;
			const current = () => !tab.closed && tab.state === state && isForegroundDocument(tab) && wasmSeq === state.wasmSeq;
			await waitLightEdit(tab);
			if (!current()) return;
			const flushed = flushEditorInputs();
			if (flushed && (await flushed === false || !current())) return;
			if (!await canvasEditor.flushInk() || !current()) return;
			if (!await canvasEditor.commitNudge() || !current()) return;
			if (!await canvasEditor.commitText() || !current()) return;
			if (!await canvasEditor.commitCrop() || !current()) return;
			await waitLightEdit(tab);
			if (!current() || tab.lightEditTask) return;
			if (document.body.hasAttribute("data-busy") || formDialogOpen()) return;
			const nextEditing = !state.editing;
			openSeq = state.openSeq;
			tab.editSwitching = true;
			busy = true;
			if (nextEditing) cancelEditorEntryPendingReads(tab);
			setBusy(true, "", 0, "", tab);
			let synced;
			try {
				synced = await callWASM("ofdgoSetEditing", nextEditing);
			} catch (err) {
				if (current() && openSeq === state.openSeq) showError(err, false);
				return;
			}
			if (tab.closed || tab.state !== state || wasmSeq !== state.wasmSeq) return;
			if (!isForegroundDocument(tab) || openSeq !== state.openSeq) {
				state.editing = nextEditing;
				if (state.doc && synced) {
					state.doc.attachments = synced.attachments || [];
					state.doc.attachmentError = synced.attachmentError || "";
				}
				tab.resources.views.clear();
				state.pageCache.clear();
				state.detachedPages.clear();
				pageView.releasePageResources(state);
				if (state.editing) {
					state.selectObjects = true;
					state.panMode = false;
					if (isForegroundDocument(tab)) pageView.updatePanControl();
				}
				const refreshing = refreshDocumentTab(tab);
				if (isForegroundDocument(tab)) openSeq = state.openSeq;
				await refreshing;
				return;
			}
			const anchor = pageView.scaleAnchor(0);
			state.editing = nextEditing;
			if (state.doc && synced) {
				state.doc.attachments = synced.attachments || [];
				state.doc.attachmentError = synced.attachmentError || "";
			}
			tab.resources.views.clear();
			state.detachedPages.clear();
			pageView.cancelStalePageRenders();
			renderDocumentFonts();
			canvasEditor.clear();
			canvasEditor.clearPages();
			canvasEditor.setTool("");
			if (!state.editing) {
				state.recoveredFonts?.clear();
				state.recoveringFonts?.clear();
				for (const layer of el.svgHost.querySelectorAll(".page-surface > .edit-layer, .page-surface > .edit-selection, .page-surface > .edit-crop, .page-surface > .edit-preview, .page-surface > .edit-drag-overlay")) {
					layer.remove();
				}
			}
			if (state.editing) {
				state.openActionPending = null;
				releaseMediaPlayers();
				state.selectObjects = true;
				pageView.setPan(false);
				loadEditorFonts(false, tab);
				scheduleBackgroundTextFont(tab);
			}
			updateControls();
			renderOutlines(false);
			if (state.renderMode === "svg" && state.pageWindow) {
				let inPlaceOK = true;
				if (state.editing) {
					inPlaceOK = await mountVisibleEditObjectsInPlace(tab, openSeq);
					if (tab.closed || tab.state !== state || wasmSeq !== state.wasmSeq) return;
				}
				if (inPlaceOK) {
					syncThumbnailEditingState();
					if (!state.editing) pageView.hydratePendingTextLayers();
					if (state.editing && state.doc?.pendingSource) completeSource(tab);
					return;
				}
				for (const [pageIdx, page] of [...state.pageCache]) {
					if (!Array.isArray(page.objects) || !page.hasEditorObjects) state.pageCache.delete(pageIdx);
				}
			}
			if (state.renderMode !== "svg") {
				state.pageCache.clear();
			}
			openSeq = advanceDocumentSequence();
			try {
				await refreshPageDisplay(anchor, openSeq);
				if (!isForegroundDocument(tab)) tab.refreshPending = true;
			} catch (err) {
				if (tab.closed || tab.state !== state || wasmSeq !== state.wasmSeq) return;
				state.editing = !state.editing;
				const restored = await callWASM("ofdgoSetEditing", state.editing).catch(() => null);
				if (tab.closed || tab.state !== state || wasmSeq !== state.wasmSeq) return;
				if (restored && state.doc) {
					state.doc.attachments = restored.attachments || [];
					state.doc.attachmentError = restored.attachmentError || "";
				}
				if (!isForegroundDocument(tab) || openSeq !== state.openSeq) {
					const refreshing = refreshDocumentTab(tab);
					if (isForegroundDocument(tab)) openSeq = state.openSeq;
					await refreshing;
					return;
				}
				renderDocumentFonts();
				updateControls();
				renderOutlines(false);
				renderMeta(true);
				if (state.renderMode !== "svg") {
					state.pageCache.clear();
				}
				openSeq = advanceDocumentSequence();
				await refreshPageDisplay(anchor, openSeq).catch(() => {});
				if (tab.closed || tab.state !== state || wasmSeq !== state.wasmSeq) return;
				if (!isForegroundDocument(tab) || openSeq !== state.openSeq) {
					if (!isForegroundDocument(tab)) tab.refreshPending = true;
					return;
				}
				showError(err, false);
			}
			return;
		} finally {
			tab.editPreparing = false;
			tab.editSwitching = false;
			if (busy && !tab.closed && (openSeq === state.openSeq || !tab.opening && tab.loadingSeq !== state.openSeq)) {
				setBusy(false, "", 0, "", tab);
				if (isForegroundDocument(tab)) updateControls();
			}
		}
	}
	const { pageIndex, fitMode, scale } = state;
	const anchor = pageView.scaleAnchor(0);
	let openSeq = state.openSeq;
	const source = state.ofdBytes;
	const originalDocument = state.doc;
	let adopted = false;
	let keepPendingSource = false;
	tab.editSwitching = true;
	try {
		cancelEditorEntryPendingReads(tab);
		setBusy(true, "正在准备编辑", null, "正在准备编辑", tab);
		const prevRevision = state.editorInfo?.revision;
		const extraPages = pageView.inViewportPages(state).filter(idx => idx !== pageIndex);
		const rawDoc = extraPages.length
			? await callWASM("ofdgoEditDocument", pageIndex, extraPages)
			: await callWASM("ofdgoEditDocument", pageIndex);
		if (tab.closed || state.doc !== originalDocument) return;
		const doc = normalizeDocument(rawDoc);
		adopted = true;
		keepPendingSource = Boolean(doc.pendingSource);
		if (!state.editorInfo || prevRevision === state.savedRevision) state.savedRevision = doc.revision;
		state.editorSyncPending = false;
		if (!state.editorInfo) state.editorViews.clear();
		else if (prevRevision !== undefined && prevRevision !== doc.revision && state.savedRevision === doc.revision) state.editorViews.set(doc.revision, { reading: true });
		if (!isForegroundDocument(tab) || openSeq !== state.openSeq) {
			state.doc = doc;
			state.editorInfo = {revision: doc.revision, canUndo: doc.canUndo, canRedo: doc.canRedo,
				pageCapabilities: doc.pageCapabilities, editWarnings: doc.editWarnings || []};
			state.dirty = state.encryptionDirty || doc.revision !== state.savedRevision;
			state.editing = true;
			if (keepPendingSource) {
				state.sourceComplete = false;
				state.pendingSourceRelease = source;
			}
			state.ofdBytes = null;
			state.selectObjects = true;
			state.panMode = false;
			if (isForegroundDocument(tab)) pageView.updatePanControl();
			state.conversionWarnings = [];
			state.objectClipboardToken = state.styleClipboard = null;
			clearTabPageCaches(state);
			updateWorkspaceDirty();
			const refreshing = refreshDocumentTab(tab);
			if (isForegroundDocument(tab)) openSeq = state.openSeq;
			await refreshing;
			if (keepPendingSource) completeSource(tab);
			return;
		}
		if (state.renderMode === "svg" && canReusePageFlowForEdit(originalDocument, doc) && !tab.pageObjectsUnsupported) {
			state.doc = doc;
			setEditorInfo(doc);
			state.editing = true;
			state.openActionPending = null;
			releaseMediaPlayers();
			state.selectObjects = true;
			if (keepPendingSource) {
				state.sourceComplete = false;
				state.pendingSourceRelease = source;
			}
			state.ofdBytes = null;
			state.conversionWarnings = [];
			state.objectClipboardToken = null;
			state.styleClipboard = null;
			state.detachedPages.clear();
			tab.worker.configurePages?.(null);
			canvasEditor.clear();
			canvasEditor.clearPages();
			canvasEditor.setTool("");
			pageView.setPan(false);
			for (const [cachedIdx, cachedPage] of state.pageCache) {
				cachedPage.revision = doc.revision;
				cachedPage.hasEditorObjects = false;
				if (doc.pages?.[cachedIdx]?.id !== undefined) cachedPage.id = doc.pages[cachedIdx].id;
			}
			for (const thumbPage of state.thumbCache.values()) {
				thumbPage.revision = doc.revision;
			}
			updateEditorTools();
			updateControls();
			renderDocumentFonts();
			renderOutlines(false);
			loadEditorFonts(false, tab);
			syncThumbnailEditingState();
			const inPlaceOK = await mountVisibleEditObjectsInPlace(tab, openSeq);
			if (tab.closed || openSeq !== state.openSeq || !isForegroundDocument(tab)) return;
			if (inPlaceOK) {
				setStatus(pageStatus(state.pageIndex, doc.pageCount));
				scheduleBackgroundTextFont(tab);
				loadDocumentDetails(openSeq);
				if (keepPendingSource) completeSource(tab);
				return;
			}
			state.pageCache.clear();
		}
		openSeq = advanceDocumentSequence();
		setEditorInfo(doc);
		state.editing = true;
		state.openActionPending = null;
		releaseMediaPlayers();
		state.selectObjects = true;
		if (keepPendingSource) {
			state.sourceComplete = false;
			state.pendingSourceRelease = source;
		}
		state.ofdBytes = null;
		state.conversionWarnings = [];
		state.objectClipboardToken = null;
		state.styleClipboard = null;
		canvasEditor.clear();
		pageView.setPan(false);
		await openDocument({ doc, openSeq, skipAutoFonts: true, pageIndex, fitMode, scale,
			keepPreview: true, preserveThumbnails: true, previewAnchor: anchor });
		if (keepPendingSource && !tab.closed && openSeq === state.openSeq) completeSource(tab);
	} catch (err) {
		if (isForegroundDocument(tab) && openSeq === state.openSeq) showError(err, false);
	} finally {
		try {
			if (nativeHost && adopted && !keepPendingSource) await releaseNative(source);
		} finally {
			tab.editSwitching = false;
			if (!tab.closed && (openSeq === state.openSeq || !tab.opening && tab.loadingSeq !== state.openSeq)) {
				setBusy(false, "", 0, "", tab);
				if (isForegroundDocument(tab)) {
					updateControls();
					if (openSeq === state.openSeq && state.editing) pageView.updatePageListCurrent(true);
				}
			}
		}
	}
}

async function confirmTextReflow(item) {
	return canEditObject(item, "reflow") && (canEditObject(item, "layoutKnown")
		|| await requestConfirmation("将重新排版原文，是否继续？"));
}

async function openCreatePanel(insert = false, packageDocument = false) {
	if (workspace.closing || state.saving && packageDocument) return;
	if (document.body.hasAttribute("data-busy")) {
		if (!insert && !packageDocument) return openEmptyDocumentTab().then(() => { if (!documentTab().busy) openCreatePanel(); });
		return;
	}
	const tab = documentTab();
	if (hasPendingCanvasEdit() && !await commitPendingEdit(tab)) return;
	if (!isForegroundDocument(tab) || workspace.closing || state.saving && packageDocument || document.body.hasAttribute("data-busy")) return;
	el.createForm.reset();
	releaseCreateImages(documentTab());
	state.createImageQueue = { entries: [], selected: null, next: 0, order: "name-asc", drag: null, observer: null, task: Promise.resolve() };
	state.createInsert = insert === true;
	state.createPackage = packageDocument === true;
	el.createTitle.textContent = state.createInsert ? "插入页面" : state.createPackage ? "新增文档" : "新建文档";
	state.createDocumentAt = state.createPackage ? managedDocumentIndex() + 1 : null;
	el.createMode.value = state.createInsert ? "images" : "blank";
	el.createSize.value = state.createInsert ? "image" : "a4";
	el.createSubmit.textContent = state.createInsert ? "插入" : state.createPackage ? "新增" : "新建";
	el.createCancel.disabled = false;
	updateCreateOptions();
	renderCreateImages();
	el.createStatus.textContent = "";
	el.createPanel.showModal();
}

function updateCreateOptions() {
	const images = el.createMode.value === "images", busy = Boolean(state.imageImporting);
	const toggle = (id, visible) => { document.getElementById(id).hidden = !visible; };
	toggle("createModeRow", !state.createInsert && !state.createPackage);
	el.createName.closest(".form-row").hidden = Boolean(state.createInsert);
	el.createName.disabled = busy || Boolean(state.createInsert);
	el.createMode.disabled = busy;
	for (const [id, input] of [["createImagesRow", el.createImages], ["createMarginRow", el.createMargin]]) {
		toggle(id, images);
		input.disabled = busy || !images;
	}
	el.createSize.disabled = busy;
	el.createSize.querySelector('[value="image"]').hidden = !images;
	el.createSize.querySelector('[value="image"]').disabled = !images;
	el.createImageQueue.hidden = !images || !state.createImageQueue?.entries.length;
	el.createImageAdd.disabled = busy;
	for (const input of el.createImageOrder.querySelectorAll("input")) input.disabled = busy;
	const dimensions = !images || el.createSize.value !== "image";
	toggle("createDimensions", dimensions);
	toggle("createDirectionRow", dimensions);
	el.createWidth.disabled = el.createHeight.disabled = busy || !dimensions;
	toggle("createPositionRow", Boolean(state.createInsert));
	el.createPosition.disabled = busy || !state.createInsert;
	el.createSubmit.disabled = busy || images && !state.createImageQueue?.entries.length;
	updateCreateDirection();
	updateCreateImageSelection();
}

function applyCreatePaper() {
	const paper = createPaperSizes[el.createSize.value];
	if (paper) {
		const [width, height] = el.createLandscape.checked ? [...paper].reverse() : paper;
		el.createWidth.value = width;
		el.createHeight.value = height;
	}
	updateCreateOptions();
}

function updateCreateDirection(matchPaper = false) {
	const width = Number(el.createWidth.value), height = Number(el.createHeight.value);
	const valid = width > 0 && height > 0;
	el.createPortrait.checked = valid && width < height;
	el.createLandscape.checked = valid && width > height;
	el.createPortrait.disabled = el.createLandscape.disabled = !valid || width === height || el.createWidth.disabled;
	if (matchPaper) el.createSize.value = Object.entries(createPaperSizes).find(([, [w, h]]) => Math.min(width, height) === w && Math.max(width, height) === h)?.[0] || "custom";
	updateCreateImagePreviews();
}

function releaseCreateImages(tab, releaseFiles = true) {
	const queue = tab.state.createImageQueue;
	if (!queue) return;
	queue.observer?.disconnect();
	const files = [];
	for (const entry of queue.entries) {
		if (entry.url) URL.revokeObjectURL(entry.url);
		if (releaseFiles && entry.file) files.push(entry.file);
	}
	queue.entries.length = 0;
	tab.state.createImageQueue = null;
	if (files.length) releaseNative(files);
}

function addCreateImages() {
	const { tab, queue } = createImagePicker || { tab: documentTab(), queue: state.createImageQueue };
	createImagePicker = null;
	const files = [...el.createImages.files];
	el.createImages.value = "";
	if (tab.closed || !queue || tab.state.createImageQueue !== queue) {
		releaseNative(files);
		return;
	}
	for (const file of files) queue.entries.push({ id: queue.next++, file, url: null, previewed: false });
	sortCreateImages(queue);
	if (isForegroundDocument(tab)) updateCreateOptions();
}

function sortCreateImages(queue = state.createImageQueue) {
	const order = queue.order;
	if (order !== "custom") queue.entries.sort((a, b) => {
		const value = order.startsWith("name") ? a.file.name.localeCompare(b.file.name, undefined, { numeric: true }) : order.startsWith("time") ? a.file.lastModified - b.file.lastModified : a.id - b.id;
		return (order.endsWith("desc") ? -value : value) || a.id - b.id;
	});
	if (queue === state.createImageQueue) renderCreateImages();
}

function updateCreateImageSelection() {
	const queue = state.createImageQueue;
	for (const row of el.createImageList.children) {
		row.dataset.selected = String(Number(row.dataset.imageId) === queue?.selected);
		row.querySelector(".create-image-select").tabIndex = row.dataset.selected === "true" ? 0 : -1;
		for (const button of row.querySelectorAll("button")) button.disabled = state.imageImporting;
		row.draggable = !state.imageImporting;
	}
}

function focusCreateImage() {
	(el.createImageList.querySelector('[data-selected="true"] .create-image-select') || el.createImageAdd).focus();
}

function reorderCreateImage(from, to) {
	const queue = state.createImageQueue;
	if (from < 0 || to < 0 || to >= queue.entries.length) return;
	if (from !== to) {
		queue.entries.splice(to, 0, queue.entries.splice(from, 1)[0]);
		queue.order = "custom";
	}
	renderCreateImages();
}

function moveCreateImage(direction) {
	const queue = state.createImageQueue, index = queue.entries.findIndex(entry => entry.id === queue.selected);
	reorderCreateImage(index, index + direction);
}

function removeCreateImage() {
	const queue = state.createImageQueue, index = queue.entries.findIndex(entry => entry.id === queue.selected);
	if (index < 0) return;
	const [entry] = queue.entries.splice(index, 1);
	if (entry.url) URL.revokeObjectURL(entry.url);
	releaseNative(entry.file);
	queue.selected = queue.entries[Math.min(index, queue.entries.length - 1)]?.id ?? null;
	renderCreateImages();
	updateCreateOptions();
}

function renderCreateImages() {
	const tab = documentTab(), queue = state.createImageQueue;
	queue.observer?.disconnect();
	const top = el.createImageList.scrollTop;
	const focused = el.createImageList.contains(document.activeElement) ? document.activeElement : null;
	const rows = new Map([...el.createImageList.children].map(row => [row.imageEntry, row]));
	for (const input of el.createImageOrder.querySelectorAll("input")) input.checked = input.value === queue.order;
	if (!queue.entries.some(entry => entry.id === queue.selected)) queue.selected = queue.entries[0]?.id ?? null;
	queue.observer = new IntersectionObserver(items => {
		for (const item of items) if (item.isIntersecting && isForegroundDocument(tab)) {
			queue.observer.unobserve(item.target);
			const entry = queue.entries.find(entry => entry.id === Number(item.target.dataset.imageId));
			if (entry && !entry.queued) {
				entry.queued = true;
				queue.task = queue.task.then(() => loadCreateImagePreview(tab, queue, entry)).finally(() => { entry.queued = false; });
			}
		}
	}, { root: el.createImageList, rootMargin: "64px" });
	for (const [index, entry] of queue.entries.entries()) {
		let row = rows.get(entry);
		if (!row) row = createImageRow(entry);
		rows.delete(entry);
		row.querySelector(".create-image-select > span").textContent = String(index + 1);
		if (el.createImageList.children[index] !== row) el.createImageList.insertBefore(row, el.createImageList.children[index] || null);
		if (!entry.previewed) queue.observer.observe(row);
	}
	for (const row of rows.values()) row.remove();
	el.createImageList.scrollTop = top;
	updateCreateImageSelection();
	if (focused) {
		if (focused.isConnected) focused.focus({ preventScroll: true });
		else focusCreateImage();
	}
}

function createImageRow(entry) {
	const row = document.createElement("div"), select = document.createElement("button"), remove = document.createElement("button"), number = document.createElement("span"), preview = document.createElement("span"), details = document.createElement("span");
	row.className = "create-image-entry";
	row.dataset.imageId = entry.id;
	row.imageEntry = entry;
	select.type = remove.type = "button";
	select.className = "create-image-select";
	select.title = entry.file.name;
	remove.className = "icon-button remove-button";
	remove.title = "移除";
	preview.className = "create-image-preview";
	preview.textContent = entry.file.name.split(".").at(-1).toUpperCase();
	details.className = "create-image-details";
	const name = document.createElement("span");
	name.textContent = entry.file.name;
	details.append(name);
	select.append(number, preview, details);
	row.append(select, remove);
	if (entry.url) showCreateImagePreview(entry, row);
	return row;
}

function showCreateImagePreview(entry, row) {
	const paper = document.createElement("span"), image = document.createElement("img");
	paper.className = "create-image-paper";
	image.src = entry.url;
	image.draggable = false;
	paper.append(image);
	row.querySelector(".create-image-preview").replaceChildren(paper);
	layoutCreateImagePreview(entry, row);
}

function updateCreateImagePreviews() {
	const queue = state.createImageQueue;
	if (!queue) return;
	const entries = new Map(queue.entries.map(entry => [entry.id, entry]));
	for (const row of el.createImageList.children) {
		const entry = entries.get(Number(row.dataset.imageId));
		if (entry?.url && row.querySelector(".create-image-paper")) layoutCreateImagePreview(entry, row);
	}
}

function layoutCreateImagePreview(entry, row) {
	const paper = row.querySelector(".create-image-paper"), image = paper.firstElementChild;
	const margin = Number(el.createMargin.value), follow = el.createSize.value === "image";
	const width = follow ? entry.width + 2 * margin : Number(el.createWidth.value);
	const height = follow ? entry.height + 2 * margin : Number(el.createHeight.value);
	const valid = Number.isFinite(width + height + margin) && margin >= 0 && width > 2 * margin && height > 2 * margin;
	paper.hidden = !valid;
	if (!valid) return;
	const scale = 46 / Math.max(width, height);
	const fit = follow ? 1 : Math.min((width - 2 * margin) / entry.width, (height - 2 * margin) / entry.height);
	paper.style.width = `${width * scale}px`;
	paper.style.height = `${height * scale}px`;
	image.style.width = `${entry.width * fit * scale}px`;
	image.style.height = `${entry.height * fit * scale}px`;
}

async function loadCreateImagePreview(tab, queue, entry) {
	if (!entry || entry.previewed || entry.loading || tab.closed || tab.state.createImageQueue !== queue || !queue.entries.includes(entry)) return;
	entry.loading = true;
	try {
		const preview = await callTabWASM(tab, "ofdgoImagePreview", entry.file);
		if (tab.closed || tab.state.createImageQueue !== queue || !queue.entries.includes(entry)) return;
		entry.width = preview.width;
		entry.height = preview.height;
		if (entry.url) URL.revokeObjectURL(entry.url);
		entry.url = URL.createObjectURL(new Blob([preview.bytes], {type:"image/png"}));
		entry.previewed = true;
		if (isForegroundDocument(tab)) {
			const current = el.createImageList.querySelector(`[data-image-id="${entry.id}"]`);
			if (current) showCreateImagePreview(entry, current);
		}
	} catch {} finally {
		entry.loading = false;
	}
}

function imagePageRequest() {
	const files = state.createImageQueue.entries.map(entry => entry.file);
	const size = el.createSize.value;
	return [files, {
		Width: size === "image" ? 0 : Number(el.createWidth.value),
		Height: size === "image" ? 0 : Number(el.createHeight.value),
		Margin: Number(el.createMargin.value),
	}];
}

async function createDocument(event) {
	event.preventDefault();
	const owner = documentTab();
	if (state.createPackage) {
		if (await changeDocument("ofdgoChangeDocument", null, "add", el.createName.value.trim() || "未命名",
			Number(el.createWidth.value), Number(el.createHeight.value), state.createDocumentAt)) {
			releaseCreateImages(owner);
			documentDialogs.closeFor(owner, el.createPanel);
		}
		return;
	}
	if (state.createInsert) {
		const at = { before: state.pageIndex, after: state.pageIndex + 1, first: 0, last: state.doc.pageCount }[el.createPosition.value];
		if (await changeDocument("ofdgoImportImages", null, ...imagePageRequest(), at, "", state.renderAnnotations)) {
			releaseCreateImages(owner);
			documentDialogs.closeFor(owner, el.createPanel);
			if (isForegroundDocument(owner) && !canvasEditor.input && !formDialogOpen()) canvasEditor.focus();
		}
		return;
	}
	if (workspace.closing) {
		return;
	}
	const title = el.createName.value.trim() || "未命名";
	const images = el.createMode.value === "images";
	const imageRequest = images ? imagePageRequest() : null;
	const width = Number(el.createWidth.value), height = Number(el.createHeight.value);
	const previous = documentTab();
	const tab = createDocumentTab();
	copyApplicationPreferences(tab.state);
	tab.state.imageImporting = images;
	tab.state.fileName = `${title.replace(/[\\/:*?"<>|]+/g, "_").replace(/\.ofd$/i, "")}.ofd`;
	const request = {controller: new AbortController(), files: imageRequest?.[0] || null};
	tab.opening = request;
	if (images) releaseCreateImages(previous, false);
	el.createPanel.close();
	const index = workspace.tabs.indexOf(previous);
	const replace = index >= 0 && !workspace.switching && !previous.state.doc && !previous.opening && !previous.state.dirty && !previous.error;
	if (replace) workspace.tabs[index] = tab;
	else workspace.tabs.push(tab);
	if (!await activateDocumentTab(tab) && workspace.active !== tab) {
		const currentIndex = workspace.tabs.findIndex(item => item.id === tab.id);
		if (replace) {
			if (currentIndex >= 0) workspace.tabs[currentIndex] = previous;
		} else if (currentIndex >= 0) {
			workspace.tabs.splice(currentIndex, 1);
		}
		await releaseDocumentTab(tab);
		renderDocumentTabs();
		return;
	}
	if (replace) await releaseDocumentTab(previous);
	let accepted = false;
	setBusy(true, "正在新建文档", null, "正在新建文档", tab);
	try {
		await ensureTabEngine(tab);
		if (tab.closed || tab.opening !== request) {
			return;
		}
		const doc = images
			? await callTabWASM(tab, "ofdgoImportImages", ...imageRequest, -1, title, tab.state.renderAnnotations)
			: await callTabWASM(tab, "ofdgoCreateDocument", title, width, height, tab.state.renderAnnotations);
		if (tab.closed || tab.opening !== request) {
			return;
		}
		tab.state.editing = true;
		tab.state.editorInfo = {revision: doc.revision, canUndo: doc.canUndo, canRedo: doc.canRedo,
			pageCapabilities: doc.pageCapabilities, editWarnings: doc.editWarnings || []};
		tab.state.dirty = true;
		tab.state.doc = doc;
		tab.opening = null;
		accepted = true;
		if (isForegroundDocument(tab)) {
			let activeDoc = doc;
			if (tab.compatibilityPending && !tab.state.saving && !tab.state.wasmExited) {
				const sentCompatibility = compatibilitySettings;
				const compatResult = await callTabWASM(tab, "ofdgoSetCompatibility", compatibilityPayload(sentCompatibility));
				if (tab.closed) return;
				if (sameCompatibilitySettings(compatibilitySettings, sentCompatibility)) tab.compatibilityPending = false;
				if (compatResult?.reloaded && compatResult.doc) activeDoc = tab.state.doc = normalizeDocument(compatResult.doc);
			}
			if (isForegroundDocument(tab)) {
				await openDocument({doc: activeDoc, skipAutoFonts: true, openSeq: tab.state.openSeq});
				if (isForegroundDocument(tab)) { updateTextFonts(null, true); updateControls(); }
			}
		}
		updateWorkspaceDirty();
	} catch (err) {
		if (!tab.closed) {
			tab.error = err.message;
			tab.status = err.message;
			if (isForegroundDocument(tab)) setEmpty(err.message);
		}
	} finally {
		if (tab.opening === request) tab.opening = null;
		tab.state.imageImporting = false;
		if (!accepted && tab.worker) await markWASMExited(tab.state.wasmSeq, null, tab);
		if (nativeHost && imageRequest?.[0]?.length) await releaseNative(imageRequest[0], tab);
		const loading = Boolean(tab.loadingSeq && tab.loadingSeq === tab.state.openSeq);
		if (!tab.closed && !loading) setBusy(false, "", 0, "", tab);
		if (isForegroundDocument(tab) && !loading) updateControls();
		renderDocumentTabs();
	}
}

function editAnnotationDetails(item) {
	state.annotationEdit = item;
	el.annotationNoteTitle.textContent = "编辑注解";
	el.annotationRemark.value = item.remark || "";
	el.annotationCreator.value = item.creator || "";
	el.annotationFields.hidden = el.annotationSubmit.hidden = false;
	el.annotationDetail.hidden = true;
	el.annotationStatus.textContent = "";
	el.annotationClose.textContent = "取消";
	el.annotationNote.showModal();
	el.annotationRemark.focus();
}

function openRedactPanel(mode, payload) {
	if (!state.editing || !state.ready || isDocumentBusy()) return;
	state.redactRequest = { mode, payload };
	el.redactStatus.textContent = "";
	el.redactPanel.showModal();
	el.redactOverlayText.focus();
}

let redactSubmitting = false;

async function submitRedactForm(event) {
	event.preventDefault();
	const req = state.redactRequest;
	if (redactSubmitting || !req || !state.editing || isDocumentBusy()) return;
	const tab = documentTab();
	const overlayText = el.redactOverlayText.value.trim();
	const options = JSON.stringify({
		fillColor: el.redactFillColor.value || "#000000",
		overlayText,
		overlayColor: el.redactOverlayColor.value || "#ffffff",
		cleanRemarks: el.redactCleanRemarks.checked,
	});
	redactSubmitting = true;
	el.redactSubmit.disabled = true;
	el.redactStatus.textContent = "";
	try {
		const fontData = overlayText ? await resolveAvailableFontBytes(tab) : null;
		if (!isForegroundDocument(tab) || !el.redactPanel.open) return;
		let saved;
		if (req.mode === "search") {
			saved = await changeDocument("ofdgoRedactSearch", null, [], req.payload.query, req.payload.searchOptions || {}, options, fontData);
		} else {
			saved = await changeDocument("ofdgoRedactRegions", null, JSON.stringify([req.payload]), options, fontData);
		}
		if (!saved) return;
		if (!isForegroundDocument(tab)) tab.state.redactRequest = null;
		documentDialogs.closeFor(tab, el.redactPanel);
		if (!isForegroundDocument(tab)) return;
		if (!canvasEditor.input && !formDialogOpen()) canvasEditor.focus();
		const report = state.lastRedactReport;
		if (req.mode === "search") {
			resetSearch(false);
		}
		if (report) {
			const total = (report.removedText || 0) + (report.maskedImages || 0) + (report.maskedPaths || 0) + (report.removedAnnotations || 0);
			const msg = total > 0 ? `已脱敏 ${total} 处` : "无匹配内容";
			if (req.mode === "search") el.searchStatus.textContent = msg;
			setStatus(msg);
		}
	} finally {
		redactSubmitting = false;
		el.redactSubmit.disabled = false;
	}
}

async function selectPickedObject(tab, scope, target) {
	if (!isForegroundDocument(tab) || !tab.state.editing || scope !== documentPanelScope(tab.state) || document.body.hasAttribute("data-busy")) return;
	const { index, id } = target;
	let current = canvasEditor.pageItem(index, id);
	if (!current) {
		const sessionSeq = tab.state.sessionSeq;
		let pending = null;
		try {
			pending = { index, ids: [id] };
			canvasEditor.pendingSelection = pending;
			const page = await pageView.renderPage(index, { fit: false });
			if (!isForegroundDocument(tab) || !tab.state.editing || sessionSeq !== tab.state.sessionSeq || scope !== documentPanelScope(tab.state)) return;
			const sequence = tab.state.openSeq;
			current = canvasEditor.pageItem(index, id);
			if (!current && page && id.includes("/")) {
				pending = { index, ids: [id] };
				canvasEditor.pendingSelection = pending;
				await loadEditorMembers(tab, page, index);
				if (!isForegroundDocument(tab) || !tab.state.editing || sequence !== tab.state.openSeq || scope !== documentPanelScope(tab.state)) return;
				const surface = pageView.pageShell(index)?.querySelector(".page-surface");
				if (surface) mountEditorObjects(index, page, surface);
				current = canvasEditor.pageItem(index, id);
			}
		} catch (err) {
			if (isForegroundDocument(tab) && scope === documentPanelScope(tab.state)) showError(err, false);
			return;
		} finally {
			if (pending && isForegroundDocument(tab) && canvasEditor.pendingSelection === pending) {
				canvasEditor.pendingSelection = null;
			}
		}
	}
	if (current && canvasEditor.selected !== current) canvasEditor.select(current);
	canvasEditor.focus();
}

function openObjectPicker(items = canvasEditor.pageItems(state.pageIndex)) {
	if (!items.length) { setStatus("页面暂无对象"); return; }
	const tab = documentTab(), scope = documentPanelScope(state);
	el.objectPickerTitle.textContent = "选择对象";
	el.objectPickerList.replaceChildren();
	const labels = { TextObject: "文字", PathObject: "图形", ImageObject: "图片", CompositeObject: "组合", Annotation: "注解", Signature: "签章" };
	const kinds = { Path: "批注", Stamp: "印章", Watermark: "水印", Link: "链接", Highlight: "高亮" };
	for (const item of [...items].reverse()) {
		const target = { index: item.index, id: item.id };
		const button = document.createElement("button");
		button.className = "button";
		button.type = "button";
		const labelID = item.id.startsWith("signature:")
			? item.id.slice(10).split(":").map(part => { try { return decodeURIComponent(part.replaceAll("+", " ")); } catch { return part; } }).join(" / ")
			: item.id.startsWith("template:")
			? item.id.slice(9).split("/").map(part => { try { return decodeURIComponent(part.replaceAll("+", " ")); } catch { return part; } }).join(" / ")
			: item.id.replace("annotation:", "");
		button.textContent = `${kinds[item.annotationType] || labels[item.type] || "对象"} · ${item.text || item.remark || labelID}`;
		button.title = button.textContent;
		button.addEventListener("click", () => {
			if (document.body.hasAttribute("data-busy")) return;
			el.objectPicker.close();
			selectPickedObject(tab, scope, target);
		});
		el.objectPickerList.append(button);
	}
	el.objectPicker.showModal();
}

function openAnnotationCreate(kind, index, box = null, item = null, info = null) {
	const page = state.doc.pages[index];
	const width = Math.min(60, page.width), height = 12;
	state.annotationCreate = { kind, index, item, info, openSeq: state.openSeq, height: box?.height || height };
	annotationFields.CreateForm.reset();
	annotationFields.Text.value = kind === "watermark" ? "水印" : "";
	annotationFields.Pages.value = String(index + 1);
	annotationFields.Target.max = state.doc.pageCount;
	annotationFields.Target.value = String(index + 1);
	annotationFields.LinkKind.querySelector('[value="keep"]').hidden = !item;
	if (kind === "link" && info) {
		annotationFields.LinkKind.value = info.linkKind;
		annotationFields.Address.value = info.linkURI || "";
		if (info.linkPage) annotationFields.Target.value = String(info.linkPage);
	}
	annotationFields.X.value = box?.x ?? (page.width - width) / 2;
	annotationFields.Y.value = box?.y ?? (page.height - height) / 2;
	annotationFields.Width.value = box?.width || width;
	annotationFields.Angle.value = kind === "watermark" ? -30 : 0;
	annotationFields.Opacity.value = kind === "watermark" ? 80 : kind === "highlight" ? 55 : 0;
	annotationFields.Color.value = "#ffeb3b";
	annotationFields.Gap.value = "10";
	annotationFields.Old.replaceChildren(...(info?.texts || []).map(text => new Option(text, text)));
	if (kind === "replace") annotationFields.Text.value = info?.texts[0] || "";
	el.annotationCreateStatus.textContent = "";
	updateAnnotationFields();
	el.annotationCreate.showModal();
	const focus = [annotationFields.Text, annotationFields.Image, annotationFields.Address].find(input => !input.disabled);
	focus?.focus();
}

function pickWatermarkArea() {
	state.annotationCreate.picking = true;
	annotationFields.Placement.value = state.annotationCreate.area ? "custom" : "page";
	el.annotationCreate.close();
	canvasEditor.select(null);
	toggleDrawingTool("annotation:watermark");
}

function placeAnnotation(index, kind, box) {
	const entry = state.annotationCreate;
	if (kind !== "watermark" || !entry?.picking) {
		openAnnotationCreate(kind, index, box);
		return;
	}
	entry.picking = false;
	const page = state.doc.pages[index], tile = annotationFields.Tile.value === "tile";
	const x = Math.max(0, Math.min(1, box.x / page.width));
	const y = Math.max(0, Math.min(1, box.y / page.height));
	const right = Math.max(x, Math.min(1, (box.x + box.width) / page.width));
	const bottom = Math.max(y, Math.min(1, (box.y + box.height) / page.height));
	if (!tile || right > x && bottom > y) {
		entry.index = index;
		entry.area = tile ? { x, y, w: right - x, h: bottom - y } : { x: (x + right) / 2, y: (y + bottom) / 2, w: 0, h: 0 };
		annotationFields.Placement.value = "custom";
		if (annotationFields.Scope.value !== "custom") annotationFields.Pages.value = String(index + 1);
		el.annotationCreateStatus.textContent = "";
	} else {
		el.annotationCreateStatus.textContent = "范围过小";
	}
	el.annotationCreate.showModal();
}

function updateAnnotationFields() {
	const { kind, item } = state.annotationCreate;
	el.annotationCreateTitle.textContent = kind === "replace" ? "替换文字"
		: `${item ? "编辑" : "添加"}${{ note: "批注", highlight: "高亮", watermark: "水印", stamp: "印章", link: "链接" }[kind]}`;
	for (const key of ["X", "Y", "Width", "Height", "Pages", "Author"]) annotationFields[key].closest(".form-row").hidden = false;
	for (const row of el.annotationCreate.querySelectorAll("[data-annotation]")) row.hidden = !row.dataset.annotation.split(" ").includes(kind);
	const image = kind === "stamp" || kind === "watermark" && annotationFields.Content.value === "image";
	annotationFields.ImageRow.hidden = !image;
	annotationFields.Image.required = image;
	annotationFields.TextRow.hidden = !["note", "highlight", "replace", "watermark"].includes(kind) || image;
	annotationFields.Text.required = !annotationFields.TextRow.hidden && kind !== "highlight";
	annotationFields.AddressRow.hidden = kind !== "link" || annotationFields.LinkKind.value !== "uri";
	annotationFields.TargetRow.hidden = kind !== "link" || annotationFields.LinkKind.value !== "page";
	annotationFields.Address.required = !annotationFields.AddressRow.hidden;
	annotationFields.Target.required = !annotationFields.TargetRow.hidden;
	annotationFields.Height.value = image ? "" : state.annotationCreate.height;
	annotationFields.Height.placeholder = image ? "等比" : "";
	if (kind === "watermark") {
		for (const key of ["X", "Y"]) annotationFields[key].closest(".form-row").hidden = true;
		annotationFields.Pages.closest(".form-row").hidden = annotationFields.Scope.value !== "custom";
		const tile = annotationFields.Tile.value === "tile";
		annotationFields.GapRow.hidden = !tile;
		annotationFields.PlacementLabel.textContent = tile ? "范围" : "位置";
		annotationFields.Placement.options[0].textContent = tile ? "整页" : "居中";
		annotationFields.Placement.options[1].textContent = tile ? "选区" : "指定";
		annotationFields.Pick.textContent = tile ? "框选" : "定位";
	}
	if (kind === "link" && item) {
		for (const key of ["X", "Y", "Width", "Height", "Pages", "Author"]) annotationFields[key].closest(".form-row").hidden = true;
	}
	for (const input of annotationFields.CreateForm.querySelectorAll("input,select,textarea")) {
		input.disabled = Boolean(input.closest("[hidden]")) || image && input === annotationFields.Height;
	}
}

async function editCanvasObject(item, point = null, singleObject = false) {
	const tab = documentTab(), state = tab.state;
	const callWASM = (name, ...args) => callTabWASM(tab, name, ...args);
	if (!state.editing || document.body.hasAttribute("data-busy") || tab.lightEditTask || canvasEditor.input) return;
	const editMembers = item.items || [item];
	if (editMembers.some(member => member?.lite)) {
		const seq = state.openSeq;
		await ensureObjectDetails(tab, item.index, editMembers, { priority: 0 });
		if (!isForegroundDocument(tab) || seq !== state.openSeq || !state.editing || canvasEditor.input) return;
	}
	if (item.items) {
		if (!item.items.every(member => member.type === "TextObject" && !member.richText)) return;
		const openSeq = state.openSeq;
		tab.editTask = true;
		setBusy(true, "", 0, "", tab);
		try {
			const ids = item.items.map(member => member.id);
			const data = await callWASM("ofdgoTextSelection", item.index, ids);
			if (!isForegroundDocument(tab) || openSeq !== state.openSeq) return;
			const faces = new Map();
			for (const font of data.fonts) {
				faces.set(font.id, await new FontFace(`ofdgo-selection-${randomID()}`, font.bytes, fontFaceStyle(font.bytes)).load());
			}
			if (!isForegroundDocument(tab) || openSeq !== state.openSeq || canvasEditor.selected !== item || !item.node?.isConnected) return;
			const face = faces.get(data.item.font);
			if (!face) throw new Error("字体不可用");
			Object.assign(item, data.item, { type: "TextObject", selectionIDs: ids, id: ids });
			canvasEditor.editText(item, face, data.source, null, faces);
		} catch (err) {
			if (isForegroundDocument(tab) && openSeq === state.openSeq) showError(err, false);
		} finally {
			tab.editTask = false;
			setBusy(false, "", 0, "", tab);
		}
		return;
	}
	if (item.type === "TableObject" && item.table) {
		await tableController.editCellAtPoint(item, point);
		return;
	}
	if (!item.richText && canEditObject(item, "children")) return selectCompositeContent(item, point);
	if (item.type === "Annotation") {
		if (item.annotationType === "Link") {
			const openSeq = state.openSeq, sessionSeq = state.sessionSeq;
			const current = () => isForegroundDocument(tab) && openSeq === state.openSeq && sessionSeq === state.sessionSeq && state.editing && !document.body.hasAttribute("data-busy");
			try {
				const info = await callWASM("ofdgoReadAnnotation", item.index, item.id);
				if (current()) openAnnotationCreate("link", item.index, item, item, info);
			} catch (error) {
				if (current()) showError(error, false);
			}
			return;
		}
		editAnnotationDetails(item);
		return;
	}
	if (item.type === "TextObject") {
		if (!canEditObject(item, "textContent") && !canEditObject(item, "rewriteText")) return;
	} else if (!canEditObject(item, item.type === "ImageObject" ? "replaceImage" : "update")) return;
	if (item.type === "PathObject") {
		el.shapeWidth.focus();
		return;
	}
	if (item.type === "ImageObject") {
		return openInsertPanel(item);
	}
	const openSeq = state.openSeq;
	tab.editTask = true;
	setBusy(true, "", 0, "", tab);
	try {
		if (!singleObject && !item.richText && !canEditObject(item, "layoutKnown")) {
			try {
				const detected = await callWASM("ofdgoDetectParagraph", item.index, item.id);
				if (!isForegroundDocument(tab) || openSeq !== state.openSeq) return;
				if (detected && !detected.single && detected.ids?.length > 1) {
					const byId = new Map(canvasEditor.pageItems(item.index).map(member => [member.id, member]));
					const members = detected.ids.map(id => byId.get(id)).filter(Boolean);
					if (members.length === detected.ids.length) {
						const faces = new Map(), resources = new Map();
						for (const font of detected.fonts || []) {
							resources.set(font.key, font.data);
							faces.set(font.key, await new FontFace(`ofdgo-paragraph-${randomID()}`, font.data, fontFaceStyle(font.data)).load());
						}
						if (!isForegroundDocument(tab) || openSeq !== state.openSeq || canvasEditor.pageItem(item.index, item.id) !== item || !item.surface?.isConnected) return;
						const firstFont = detected.model.runs[0]?.format?.font || item.font;
						const firstFace = faces.get(firstFont) || faces.values().next().value;
						if (firstFace) {
							const paragraphItem = {
								...item, id: detected.ids[0], paragraphIDs: detected.ids, items: members,
								sourceItem: item, lineCount: detected.lineCount,
								x: detected.bounds.x, y: detected.bounds.y, width: detected.bounds.width, height: detected.bounds.height,
								textFrame: detected.frame, richText: detected.model,
								capabilities: { ...item.capabilities, textContent: true, reflow: true, layoutKnown: true, replaceFont: true, paint: true },
							};
							canvasEditor.editText(paragraphItem, firstFace, null, { model: detected.model, faces, resources, frame: detected.frame, reflow: true });
							setStatus(`已智能聚合${detected.lineCount}行段落，支持自动换行重排（按住Ctrl双击可单行编辑）`);
							return;
						}
					}
				}
			} catch {
				if (!isForegroundDocument(tab) || openSeq !== state.openSeq) return;
			}
		}
		const data = await callWASM("ofdgoEditorFont", item.font, !canEditObject(item, "layoutKnown"), item.index, item.id);
		if (!isForegroundDocument(tab) || openSeq !== state.openSeq) return;
		const face = new FontFace(`ofdgo-edit-${item.font}`, data.bytes, fontFaceStyle(data.bytes));
		await face.load();
		if (!isForegroundDocument(tab) || openSeq !== state.openSeq) return;
		const rich = await loadRichText(item, face, tab, data.bytes);
		if (!isForegroundDocument(tab) || openSeq !== state.openSeq) return;
		const source = rich ? null : await callWASM("ofdgoPreviewText", item.index, item.id, item.text);
		if (isForegroundDocument(tab) && openSeq === state.openSeq && canvasEditor.pageItem(item.index, item.id) === item && item.surface?.isConnected) {
			canvasEditor.editText(item, face, source, rich);
			canvasEditor.input.fontResource = data.bytes;
		}
	} catch (err) {
		if (isForegroundDocument(tab) && openSeq === state.openSeq) {
			showError(err, false);
		}
	} finally {
		tab.editTask = false;
		setBusy(false, "", 0, "", tab);
	}
}

function objectParent(item) {
	const ids = (item?.items?.map(member => member.id) || (Array.isArray(item?.id) ? item.id : item ? [item.id] : [])).filter(id => typeof id === "string");
	const parents = ids.map(id => id.includes("/") ? id.slice(0, id.lastIndexOf("/")) : "");
	return parents.every(parent => parent === parents[0]) ? parents[0] || "" : null;
}

function pasteScopeParent(item) {
	const members = item?.items || (item ? [item] : []);
	if (!members.length) return "";
	const parents = members.map(member => member?.parent || "");
	return parents.every(parent => parent === parents[0]) ? parents[0] || "" : "";
}

function mountEditorObjects(index, page, surface) {
	const objects = [];
	const append = members => {
		for (const item of members) {
			if (!state.renderAnnotations && item.type === "Annotation") continue;
			objects.push(item);
			const children = page.members?.get(item.id);
			if (children) append(children);
		}
	};
	append(page.objects || []);
	canvasEditor.mount(index, { ...page, objects }, surface);
	pageView.syncSurfaceOverlayScale(surface);
}

function changeAnnotations(item, action, ...args) {
	return changeDocument("ofdgoChangeAnnotations", { ...item, id: item.items ? item.id : [item.id] }, action, ...args);
}

async function loadEditorMembers(tab, page, index, selection = canvasEditor.pendingSelection) {
	const state = tab.state, openSeq = state.openSeq;
	const pending = selection || canvasEditor.pendingSelection;
	const ids = (pending?.index === index ? pending.ids || [] : canvasEditor.items().filter(item => item.index === index).map(item => item.id)).filter(id => typeof id === "string" && id);
	page.members ||= new Map();
	const paths = new Set();
	for (const id of ids) {
		const parts = id.split("/");
		for (let i = 1; i < parts.length; i++) paths.add(parts.slice(0, i).join("/"));
	}
	for (const key of [...paths].sort((a, b) => a.split("/").length - b.split("/").length)) {
		if (page.members.has(key)) continue;
		const parent = key.includes("/") ? (page.members.get(key.slice(0, key.lastIndexOf("/"))) || page.objects) : page.objects;
		if (!parent?.some(item => item.id === key && canEditObject(item, "children"))) continue;
		const members = await callTabWASM(tab, "ofdgoCompositeObjects", index, key);
		if (!isForegroundDocument(tab) || openSeq !== state.openSeq) return;
		page.members.set(key, members);
	}
}

async function selectCompositeContent(item, point) {
	const tab = documentTab(), state = tab.state, openSeq = state.openSeq;
	const page = state.pageCache.get(item.index), surface = item.surface;
	if (!page) return;
	const original = canvasEditor.selected;
	tab.editTask = true;
	setBusy(true, "", 0, "", tab);
	let target = item;
	try {
		page.members ||= new Map();
		const rect = point && surface.getBoundingClientRect();
		const tolerance = point ? 3 * page.width / (state.rotation % 180 ? rect.height : rect.width) : 0;
		if (canEditObject(target, "children") && !target.richText) {
			const key = target.id;
			let members = page.members.get(key);
			if (!members) {
				members = await callTabWASM(tab, "ofdgoCompositeObjects", item.index, key);
				if (!isForegroundDocument(tab) || openSeq !== state.openSeq || canvasEditor.selected !== original || !surface.isConnected) return;
				page.members.set(key, members);
			}
			const next = point ? [...members].reverse().find(member => member.type === "TextObject" || canEditObject(member, "children")
				? point.x >= member.x && point.x <= member.x + member.width && point.y >= member.y && point.y <= member.y + member.height
				: canvasEditor.contains(member, point, tolerance)) : members[0];
			if (next) target = next;
		}
		if (target.id === item.id) return;
		mountEditorObjects(item.index, page, surface);
		target = canvasEditor.pageItems(item.index).find(member => member.id === target.id);
		canvasEditor.select(target);
		canvasEditor.focus();
	} catch (err) {
		if (isForegroundDocument(tab) && openSeq === state.openSeq) showError(err, false);
		return;
	} finally {
		tab.editTask = false;
		setBusy(false, "", 0, "", tab);
	}
}

async function startImageCrop(item) {
	const tab = documentTab(), state = tab.state;
	if (item?.lite) {
		const seq = state.openSeq;
		await ensureObjectDetails(tab, item.index, [item], { priority: 0 });
		if (!isForegroundDocument(tab) || seq !== state.openSeq || !item.surface?.isConnected) return;
	}
	if (item.scoped) {
		canvasEditor.startCrop(item, { svg: item.surface.querySelector(".ofd-svg").cloneNode(true), urls: [] });
		return;
	}
	const openSeq = state.openSeq;
	const urls = [];
	let mounted = false;
	tab.editTask = true;
	setBusy(true, "", 0, "", tab);
	try {
		const page = await callTabWASM(tab, "ofdgoPreviewImage", item.index, item.id);
		if (!isForegroundDocument(tab) || openSeq !== state.openSeq || !item.surface.isConnected) return;
		const images = new Map(state.svgImages);
		for (const image of page.images) {
			if (images.has(image.name)) continue;
			const url = URL.createObjectURL(new Blob([image.bytes], { type: image.mime }));
			urls.push(url);
			images.set(image.name, { url });
		}
		await Promise.all(urls.map(url => {
			const image = new Image();
			image.src = url;
			return image.decode();
		}));
		if (!isForegroundDocument(tab) || openSeq !== state.openSeq || canvasEditor.selected !== item) return;
		const svg = pageView.parseSVG(page.svg, `crop${openSeq}-${item.id}`, images);
		svg.classList.add("ofd-svg");
		canvasEditor.startCrop(item, { svg, urls });
		mounted = true;
	} catch (err) {
		if (isForegroundDocument(tab) && openSeq === state.openSeq) showError(err, false);
	} finally {
		if (!mounted) urls.forEach(url => URL.revokeObjectURL(url));
		tab.editTask = false;
		setBusy(false, "", 0, "", tab);
	}
}

function openInsertPanel(item = null) {
	if (!state.editing || document.body.hasAttribute("data-busy")) {
		return;
	}
	el.insertForm.reset();
	state.insertObject = item;
	el.insertTitle.textContent = item ? "替换图片" : "添加图片";
	el.insertFitRow.hidden = !item || Boolean(item.scoped);
	el.insertSubmit.textContent = item ? "替换" : "添加";
	el.insertStatus.textContent = "";
	el.insertPanel.showModal();
	el.insertImage.focus();
}

function currentTextStyle() {
	if (!canvasEditor.input && canvasEditor.selected?.type === "TableObject" && !canvasEditor.selected.items) {
		const cellStyle = tableController.currentCellStyle(canvasEditor.selected);
		if (cellStyle) return cellStyle;
	}
	const text = selectedText(canvasEditor.selected) || state.textDefaults;
	if (canvasEditor.input?.rich) {
		const rich = canvasEditor.input.rich, layout = richTextLayout(rich.model, ...rich.selection());
		return { ...text, ...rich.state(), ...textFaceStyle(rich.selectedRuns().map(run => run.format)), ...layout, paragraphHeight: layout.lineHeight };
	}
	if (text.richText) {
		const formats = text.richText.runs.map(run => effectiveTextFormat(run.format));
		const layout = richTextLayout(text.richText);
		return { ...text, ...layout, paragraphHeight: layout.lineHeight, ...Object.fromEntries(["font", "size", "color", "bold", "italic", "underline", "strikeout", "shadow", "background"]
			.map(key => [key, formats.every(format => format[key] === formats[0]?.[key]) ? formats[0]?.[key] : undefined])) };
	}
	if (text.items) return { ...text, ...textFaceStyle(text.items.flatMap(item => textFontRuns(item).map(run => run.format))), ...(canvasEditor.input?.style || null) };
	return text === state.textDefaults ? text : effectiveTextFormat(canvasEditor.input?.style ? { ...text, ...canvasEditor.input.style } : text);
}

function documentFontChoice(id) {
	const font = state.doc?.fonts?.find(font => font.id === id);
	return { ...(font?.status !== "fallback" && font?.status !== "missing" ? font?.matchedFace : null), id: `embedded:${id}`, name: font?.fontName || id, familyName: font?.familyName || "", embedded: true };
}

function textFontChoice(id) {
	const rich = canvasEditor.input?.rich;
	const choice = rich?.choices.get(id);
	return choice ? { ...choice, richKey: id } : id ? documentFontChoice(id) : state.textDefaults.fontChoice;
}

function effectiveTextFormat(format) {
	const font = textFontChoice(format.font), face = canvasEditor.input?.rich?.faces.get(format.font);
	return { ...format, bold: Boolean(format.bold || font?.bold || Number(face?.weight) >= 600), italic: Boolean(format.italic || font?.italic || face?.style === "italic") };
}

function textFaceStyle(formats) {
	formats = formats.map(effectiveTextFormat);
	return Object.fromEntries(["bold", "italic"].map(key => [key, formats.every(format => format[key] === formats[0]?.[key]) ? formats[0]?.[key] : undefined]));
}

function textFontRuns(item) {
	return (item?.items || [item || state.textDefaults]).flatMap(item => item.richText?.runs || [{ text: item.text || "", format: { font: item.font || "", bold: Boolean(item.bold), italic: Boolean(item.italic) } }]);
}

function textFontSource(font) {
	return font.embedded ? "embedded" : font.file || ["stored", "upload"].includes(font.source) ? "upload" : "system";
}

function textFontIdentity(font) {
	return `${textFontSource(font)}:${font.embedded ? font.richKey || font.id?.slice(9) : font.id ?? font.postscriptName}`;
}

async function groupTextFonts(fonts, tab = documentTab()) {
	if (!fonts.some(font => font.familyKey)) return fonts.map((_, index) => [index]);
	const { groups } = await callTabWASM(tab, "ofdgoFontMenu", JSON.stringify({ faces: fonts.map(font => ({ familyKey: font.familyKey, bold: font.bold, italic: font.italic })), sources: fonts.map(textFontSource) }));
	return groups;
}

function sharedTextFont(formats) {
	const choices = formats.map(format => textFontChoice(format.font));
	const first = choices[0];
	return first && choices.every(font => font && (font.familyKey && font.familyKey === first.familyKey && textFontSource(font) === textFontSource(first) || textFontIdentity(font) === textFontIdentity(first))) ? formats[0].font : undefined;
}

async function loadRichText(item, firstFace, tab = documentTab(), firstData = null, reflow = false) {
	const wasmSeq = tab.state.wasmSeq;
	const callWASM = (name, ...args) => {
		if (tab.closed || wasmSeq !== tab.state.wasmSeq) throw new Error("文档已更改");
		return callTabWASM(tab, name, ...args);
	};
	const prepared = item.richText ? { model: item.richText, frame: item.textFrame } : await callWASM("ofdgoGetRichText", item.index, item.id, reflow);
	if (prepared.unsupported) return null;
	const model = prepared.model;
	const remaining = firstData ? { ...model, runs: model.runs.filter(run => run.format.font !== item.font) } : model;
	const fontData = remaining.runs.length ? await callWASM("ofdgoRichTextFonts", JSON.stringify(remaining)) : [];
	const resources = new Map(fontData.map(font => [font.key, font.data]));
	if (firstData) resources.set(item.font, firstData);
	const faces = new Map(), pending = [...new Set(model.runs.map(run => run.format.font))];
	await Promise.all(Array.from({ length: Math.min(4, pending.length) }, async () => {
		while (pending.length) {
			const id = pending.shift(), data = id === item.font && firstFace ? null : resources.get(id);
			const face = data ? await new FontFace(`ofdgo-rich-${randomID()}`, data, fontFaceStyle(data)).load() : firstFace;
			if (tab.closed || wasmSeq !== tab.state.wasmSeq) throw new Error("文档已更改");
			faces.set(id, face);
		}
	}));
	return { model, faces, resources, frame: prepared.frame, reflow };
}

async function ensureRichInput(reflow = false) {
	let editing = canvasEditor.input;
	if (!editing) {
		const item = canvasEditor.selected;
		if (!item || item.items || item.type !== "TextObject") return false;
		await editCanvasObject(item);
		editing = canvasEditor.input;
	}
	if (!editing) return false;
	if (editing.rich) return true;
	if (editing.item.selectionIDs) return false;
	if (editing.composing || editing.saving) return false;
	const tab = documentTab();
	let rich = await loadRichText(editing.item, editing.face, tab, editing.fontResource, reflow);
	if (canvasEditor.input !== editing || !isForegroundDocument(tab)) return false;
	if (!rich && !reflow) {
		if (!await confirmTextReflow(editing.item)) return false;
		rich = await loadRichText(editing.item, editing.face, tab, editing.fontResource, true);
	}
	if (canvasEditor.input !== editing || !isForegroundDocument(tab)) return false;
	if (!rich) throw new Error("文字暂不可重排");
	return Boolean(editing.rich) || canvasEditor.promoteText(rich);
}

async function reflowCanvasText() {
	const editing = canvasEditor.input;
	if (document.body.hasAttribute("data-busy") || !editing?.source || editing.composing || editing.saving || !canEditObject(editing.item, "reflow")) return;
	if (!await requestConfirmation("将重新排版原文，是否继续？")) return;
	editing.reflow = true;
	canvasEditor.recordSourceText();
	await canvasEditor.previewSourceText();
	updateObjectControls(canvasEditor.selected, true);
}

function bindEditorInput(input, change) {
	editorInputs.set(input, { input, change, pending: null, task: null, handled: false });
	const remember = () => {
		if (input.type === "color") {
			delete input.dataset.mixed;
			input.classList.remove("mixed-color");
			const tableContext = Boolean(canvasEditor.input?.item?.tableCell || canvasEditor.selected?.type === "TableObject" && !canvasEditor.selected.items);
			if (input === el.textColor) textColorChoice = input.value;
			else if (input === textBackground) textBackgroundChoice = input.value;
			else if (input === el.shapeFillColor && !tableContext) shapeFillColorChoice = input.value;
			else if (input === el.shapeStrokeColor && !tableContext) shapeStrokeColorChoice = input.value;
			syncColorIndicator(input);
		}
		const control = editorInputs.get(input);
		control.pending = { value: input.value, tab: documentTab(), content: documentContentKey(state), editing: canvasEditor.input, selected: canvasEditor.selected };
		control.handled = false;
	};
	input.addEventListener("input", remember);
	input.addEventListener("change", () => {
		const control = editorInputs.get(input);
		let task;
		if (!control.handled) {
			if (!control.pending) remember();
			task = flushEditorInput(control);
		}
		control.handled = false;
		return task;
	});
}

function flushEditorInput(control) {
	if (control.task || !control.pending) return control.task;
	control.task = (async () => {
		let ok = true;
		while (control.pending) {
			const pending = control.pending;
			control.pending = null;
			control.handled = true;
			const tableCell = pending.editing?.item?.tableCell;
			const tableStyleInput = control.input === el.shapeFillColor || control.input === el.shapeStrokeColor || control.input === el.shapeWidth;
			if (tableCell && tableStyleInput && canvasEditor.input === pending.editing && pending.editing.commitPromise) {
				await pending.editing.commitPromise.catch(() => {});
				await waitLightEdit(pending.tab);
			}
			const sameTable = Boolean(
				tableCell
				&& tableStyleInput
				&& !canvasEditor.input
				&& canvasEditor.selected?.type === "TableObject"
				&& !canvasEditor.selected.items
				&& canvasEditor.selected.id === tableCell.item.id
				&& canvasEditor.selected.index === tableCell.item.index
			);
			if (!isForegroundDocument(pending.tab) || pending.content !== documentContentKey(state)
				|| !sameTable && (pending.editing !== canvasEditor.input || pending.selected !== canvasEditor.selected)) continue;
			control.input.value = pending.value;
			if (await control.change(pending.value) === false) ok = false;
		}
		return ok;
	})().finally(() => { control.task = null; });
	return control.task;
}

function flushEditorInputs(event, textOnly = false) {
	const skipTableStyle = Boolean(textOnly && canvasEditor.input?.item?.tableCell);
	const tasks = [...editorInputs.values()].filter(control => (!event || !control.input.contains(event.target))
		&& (!skipTableStyle || control.input !== el.shapeFillColor && control.input !== el.shapeStrokeColor && control.input !== el.shapeWidth))
		.map(flushEditorInput).concat(fontPicker.prepareCommit(event), sizePicker.prepareCommit(event), canvasEditor.input?.fontTask).filter(Boolean);
	return tasks.length ? Promise.all(tasks).then(results => results.every(result => result !== false)) : null;
}

async function changeRangeFormat(key, value) {
	if (!state.ready || document.body.hasAttribute("data-busy") || canvasEditor.input?.composing) return false;
	const tab = documentTab(), editing = canvasEditor.input;
	try {
		if (!editing && tableController.activeItem()) {
			const openSeq = tab.state.openSeq;
			await waitLightEdit(tab);
			if (!isForegroundDocument(tab) || openSeq !== tab.state.openSeq || !tab.state.editing || tab.state.exporting || document.body.hasAttribute("data-busy") || canvasEditor.input) return false;
			const item = tableController.activeItem();
			if (!item) return false;
			const current = tableController.currentCellStyle(item)?.[key];
			if (key === "bold" || key === "italic") return await changeTextFace(null, key, value ?? current !== true);
			const patch = { [key]: value ?? (key === "background" ? current ? "" : textBackgroundChoice : current !== true) };
			return await tableController.formatCells(item, patch);
		}
		if (key === "bold" || key === "italic") return changeTextFace(null, key, value ?? currentTextStyle()[key] !== true);
		if (!canvasEditor.selected && !canvasEditor.input) {
			state.textDefaults[key] = value ?? (key === "background" ? state.textDefaults.background ? "" : textBackgroundChoice : !state.textDefaults[key]);
			updateObjectControls(null); return true;
		}
		const item = canvasEditor.selected;
		if (!canvasEditor.input && item) {
			const reflow = !canEditObject(item, "layoutKnown");
			if (reflow && !await confirmTextReflow(item)) return false;
			const current = currentTextStyle()[key];
			const patch = { [key]: value ?? (key === "background" ? current ? "" : textBackgroundChoice : current !== true) };
			return Boolean(await changeDocument("ofdgoFormatText", { ...item, id: (item.items || [item]).map(member => member.id) }, JSON.stringify(patch), reflow));
		}
		if (canvasEditor.input?.item.selectionIDs) return false;
		if (!await ensureRichInput()) return false;
		const rich = canvasEditor.input.rich, current = rich.state()[key];
		rich.apply({ [key]: value ?? (key === "background" ? current ? "" : textBackgroundChoice : current !== true) });
		return true;
	} catch (error) {
		if (isForegroundDocument(tab) && (!editing || canvasEditor.input === editing)) showError(error, false);
		return false;
	}
}

function stripSubsetFontPrefix(name) {
	const value = String(name || "").trim();
	return /^[A-Z]{6}\+/.test(value) ? value.slice(7).trim() : value;
}

function normalizeFontAlias(name) {
	let cleaned = stripSubsetFontPrefix(name).replace(/\\/g, "/");
	const slash = cleaned.lastIndexOf("/");
	if (slash >= 0) cleaned = cleaned.slice(slash + 1);
	cleaned = cleaned.replace(/\.(?:ttf|otf|ttc|otc|woff2?|pfb|pfa)$/i, "");
	return cleaned.normalize("NFKC").toLocaleLowerCase().replace(/[\s_-]+/g, "");
}

function fontChoiceStyle(font) {
	const style = String(font?.style || font?.menuStyle || "");
	const bold = typeof font?.bold === "boolean" ? font.bold : /\b(?:bold|semibold|demibold|extrabold|ultrabold|black|heavy)\b|粗体|加粗|特粗/i.test(style);
	const italic = typeof font?.italic === "boolean" ? font.italic : /\b(?:italic|oblique)\b|斜体/i.test(style);
	return { bold, italic };
}

function fontChoiceAliases(font) {
	const set = new Set();
	if (!font) return set;
	const add = value => {
		const norm = normalizeFontAlias(value);
		if (norm) set.add(norm);
	};
	add(font.postscriptName);
	add(font.fullName);
	add(font.family);
	add(font.menuFamily);
	add(font.name);
	add(font.fontName);
	add(font.familyName);
	for (const alias of font.names || []) add(alias);
	return set;
}

function fontAliasesIntersect(a, b) {
	if (!a.size || !b.size) return false;
	for (const value of a) if (b.has(value)) return true;
	return false;
}

async function recoverEmbeddedFont(tab, id, text, item = null) {
	if (!tab || tab.closed || !id) return null;
	const target = tab.state;
	const openSeq = target.openSeq, wasmSeq = target.wasmSeq;
	const current = () => !tab.closed && openSeq === target.openSeq && wasmSeq === target.wasmSeq;
	const callWASM = (name, ...args) => {
		if (!current()) throw new Error("文档已更改");
		return callTabWASM(tab, name, ...args);
	};
	const pageIndex = typeof item?.index === "number" ? item.index : null;
	const objectKey = item?.tableCell ? item.tableCell.item.id
		: (typeof item?.paragraphIDs?.[0] === "string" ? item.paragraphIDs[0]
			: typeof item?.selectionIDs?.[0] === "string" ? item.selectionIDs[0]
			: (item && !item.draft && typeof item.id === "string" ? item.id : ""));
	const scopePrefix = objectKey.includes("/") ? objectKey.slice(0, objectKey.lastIndexOf("/")) : "";
	const cacheKey = `${openSeq}:${pageIndex ?? ""}:${scopePrefix}:${id}`;
	const cached = target.recoveredFonts?.get(cacheKey);
	if (cached) {
		try {
			await callWASM("ofdgoCheckTextFont", cached.data, text);
			if (current()) return { key: id, data: cached.data, choice: cached.choice };
		} catch {
			if (!current()) return null;
		}
	}
	const inFlight = target.recoveringFonts?.get(cacheKey);
	if (inFlight) {
		const shared = await inFlight;
		if (!shared || !current()) return null;
		try {
			await callWASM("ofdgoCheckTextFont", shared.data, text);
			if (current()) return shared;
		} catch {
			if (!current()) return null;
		}
	}
	const runRecovery = async () => {
		if (!fontManager.catalogLoaded && fontManager.canReadLocal() && fontManager.permission !== "denied"
			&& (nativeHost || fontManager.permission === "granted" || fontManager.catalogPromise)) {
			await loadEditorFonts(false, tab, true).catch(() => {});
			if (!current()) return null;
		}
		let source = null;
		try {
			const original = (pageIndex !== null
				? await callWASM("ofdgoEditorFont", id, false, pageIndex, objectKey)
				: await callWASM("ofdgoEditorFont", id)).bytes;
			if (!current()) return null;
			const faces = await callWASM("ofdgoFontFaces", original);
			if (!current()) return null;
			source = faces?.[0] || null;
		} catch {
			if (!current()) return null;
		}
		const docFont = target.doc?.fonts?.find(font => font.id === id);
		const sourcePS = normalizeFontAlias(source?.postscriptName);
		const sourceKey = source?.familyKey || "";
		const sourceStyle = source ? { bold: Boolean(source.bold), italic: Boolean(source.italic) }
			: docFont?.matchedFace ? fontChoiceStyle(docFont.matchedFace) : { bold: false, italic: false };
		const sourceAliases = fontChoiceAliases(source);
		for (const alias of fontChoiceAliases(docFont)) sourceAliases.add(alias);
		for (const alias of fontChoiceAliases(docFont?.matchedFace)) sourceAliases.add(alias);
		if (!sourcePS && !sourceAliases.size) return null;
		const tried = new Set();
		const tryRecover = async () => {
			const tiers = [[], [], []];
			for (const font of fontManager.editorFonts()) {
				if (font.disabled) continue;
				const triedKey = `${textFontIdentity(font)}:${font.index ?? -1}`;
				if (tried.has(triedKey)) continue;
				const fontPS = normalizeFontAlias(font.postscriptName);
				const style = fontChoiceStyle(font);
				if (sourcePS && fontPS === sourcePS && sourceKey && font.familyKey && font.familyKey === sourceKey) {
					tiers[0].push(font);
				} else if (sourcePS && fontPS === sourcePS && style.bold === sourceStyle.bold && style.italic === sourceStyle.italic) {
					tiers[1].push(font);
				} else if (style.bold === sourceStyle.bold && style.italic === sourceStyle.italic && fontAliasesIntersect(sourceAliases, fontChoiceAliases(font))) {
					tiers[2].push(font);
				}
			}
			for (const tier of tiers) {
				for (const choice of tier) {
					tried.add(`${textFontIdentity(choice)}:${choice.index ?? -1}`);
					try {
						const data = await readTextFont(choice, tab);
						if (!current()) return null;
						const [face] = await callWASM("ofdgoFontFaces", data);
						if (!current() || !face) continue;
						if (Boolean(face.bold) !== sourceStyle.bold || Boolean(face.italic) !== sourceStyle.italic) continue;
						const facePS = normalizeFontAlias(face.postscriptName);
						const faceAliases = fontChoiceAliases(face);
						if (!(sourcePS && facePS === sourcePS || fontAliasesIntersect(sourceAliases, faceAliases))) continue;
						await callWASM("ofdgoCheckTextFont", data, text);
						if (!current()) return null;
						const enriched = { ...choice, menuFamily: face.menuFamily, menuStyle: face.menuStyle, familyKey: face.familyKey, bold: face.bold, italic: face.italic, names: face.names };
						target.recoveredFonts ||= new Map();
						for (const key of target.recoveredFonts.keys()) {
							if (!key.startsWith(`${openSeq}:`)) target.recoveredFonts.delete(key);
						}
						target.recoveredFonts.set(cacheKey, { data, choice: enriched });
						return { key: id, data, choice: enriched };
					} catch {
						if (!current()) return null;
					}
				}
			}
			return null;
		};
		let recovered = await tryRecover();
		if (recovered || !current()) return recovered;
		const needsFaces = fontManager.userFonts.some(font => font.enabled && !font.faces)
			|| fontManager.catalog.some(font => font.blob && !font.menuFamily && !font.metadataFailed);
		if (needsFaces) {
			await loadEditorFonts(false, tab, true).catch(() => {});
			if (!current()) return null;
			recovered = await tryRecover();
		}
		return recovered;
	};
	target.recoveringFonts ||= new Map();
	const task = runRecovery();
	target.recoveringFonts.set(cacheKey, task);
	try { return await task; }
	finally { if (target.recoveringFonts?.get(cacheKey) === task) target.recoveringFonts.delete(cacheKey); }
}

function selectionHasMultipleFonts(item) {
	return Boolean(item?.selectionIDs && item.items && new Set(item.items.map(member => member.font).filter(Boolean)).size > 1);
}

async function previewCanvasText(item, value, font, size, reflow, color = null) {
	const tab = documentTab();
	const run = fontData => item.selectionIDs
		? callWASM("ofdgoPreviewTextSelection", item.index, item.selectionIDs, value, fontData || null, size, color, !!reflow)
		: callWASM("ofdgoPreviewText", item.index, item.id, value, fontData || null, size, !!reflow);
	try {
		return await run(font);
	} catch (error) {
		const id = error.missingGlyphs?.fontID;
		if (!id || font || selectionHasMultipleFonts(item)) throw error;
		const recovered = await recoverEmbeddedFont(tab, id, value, item);
		if (!recovered) throw error;
		const preview = await run(recovered.data);
		let face = null;
		try { face = await new FontFace(`ofdgo-recovered-${randomID()}`, recovered.data, fontFaceStyle(recovered.data)).load(); }
		catch {}
		return { ...preview, recoveredFont: { face, fontData: recovered.data, fontChoice: recovered.choice } };
	}
}

async function resolveSourceTextFont(tab, item, value, fontData, color, reflow) {
	if (fontData) return fontData;
	const editing = canvasEditor.input;
	const size = editing?.style?.size ?? (item.selectionIDs ? null : item.size);
	try {
		if (item.selectionIDs) {
			await callTabWASM(tab, "ofdgoPreviewTextSelection", item.index, item.selectionIDs, value, null, size, color, !!reflow);
		} else {
			await callTabWASM(tab, "ofdgoPreviewText", item.index, item.id, value, null, size, !!reflow);
		}
		return null;
	} catch (error) {
		const id = error.missingGlyphs?.fontID;
		if (!id || selectionHasMultipleFonts(item)) throw error;
		const recovered = await recoverEmbeddedFont(tab, id, value, item);
		if (!recovered) throw error;
		if (editing && canvasEditor.input === editing && !editing.rich) {
			editing.fontData = recovered.data;
			editing.fontChoice = recovered.choice;
		}
		return recovered.data;
	}
}

function commitCanvasText(item, value, fontData, color = null, reflow = false) {
	const tab = documentTab();
	if (item.selectionIDs) {
		return changeDocument("ofdgoUpdateTextSelection", item, value,
			() => resolveSourceTextFont(tab, item, value, fontData, color, reflow),
			canvasEditor.input?.style?.size ?? null, color, reflow);
	}
	if (item.draft) {
		return changeDocument("ofdgoInsertText", null, item.index, value, fontData || item.fontData, item.x, item.y, item.size, item.color, item.width, item.wrap, item.align, item.paragraphHeight, item.letterSpacing, ...textIndents(item));
	}
	return changeDocument("ofdgoUpdateText", item, value,
		() => resolveSourceTextFont(tab, item, value, fontData, color, reflow),
		item.size, color, reflow);
}

async function validateRichText(item, model, width, fonts = [], tab = documentTab()) {
	const state = tab.state;
	const callWASM = (name, ...args) => callTabWASM(tab, name, ...args);
	const openSeq = state.openSeq, wasmSeq = state.wasmSeq, editing = canvasEditor.input;
	model = structuredClone(model);
	const prepared = [...fonts], attempted = new Set();
	while (true) {
		try {
			await callWASM("ofdgoPreviewRichText", item.index, item.draft || item.paragraphIDs ? "" : item.id, JSON.stringify(model), width, prepared);
			if (tab.closed || wasmSeq !== state.wasmSeq || openSeq !== state.openSeq) throw new Error("文档已更改");
			return prepared;
		} catch (error) {
			const id = error.missingGlyphs?.fontID;
			if (!id || attempted.has(id) || prepared.some(font => font.key === id) || tab.closed || wasmSeq !== state.wasmSeq || openSeq !== state.openSeq) throw error;
			attempted.add(id);
			const text = model.runs.filter(run => run.format.font === id).map(run => run.text).join("");
			const recovered = await recoverEmbeddedFont(tab, id, text, item);
			if (!recovered || tab.closed || wasmSeq !== state.wasmSeq || openSeq !== state.openSeq) throw error;
			prepared.push({ key: id, data: recovered.data });
			if (isForegroundDocument(tab) && editing?.rich && canvasEditor.input === editing && !editing.saving) {
				const rich = editing.rich;
				let face = null;
				try { face = await new FontFace(`ofdgo-recovered-${randomID()}`, recovered.data, fontFaceStyle(recovered.data)).load(); }
				catch {}
				if (!tab.closed && isForegroundDocument(tab) && openSeq === state.openSeq && canvasEditor.input === editing) {
					rich.imports.set(id, recovered.data);
					rich.choices.set(id, recovered.choice);
					if (face) {
						const previous = rich.faces.get(id);
						rich.faces.set(id, face);
						if (previous && ![...rich.faces.values()].includes(previous)) document.fonts.delete(previous);
						document.fonts.add(face);
					}
					if (!editing.composing && !editing.saving) {
						rich.selection();
						rich.render();
						updateObjectControls(canvasEditor.selected);
						updateTextFonts(canvasEditor.selected, true);
					}
				}
			}
		}
	}
}

function saveRichText(item, model, fonts = [], box = item) {
	const tab = documentTab();
	if (item.tableCell) {
		const width = box.frameWidth ?? item.textFrame?.width ?? box.width;
		return changeDocument("ofdgoTableCellRichText", item.tableCell.item, item.tableCell.row, item.tableCell.col, JSON.stringify(model),
			() => validateRichText(item, model, width, fonts, tab));
	}
	if (item.paragraphIDs) {
		const width = box.frameWidth ?? item.textFrame?.width ?? box.width;
		const boundary = { x: box.x, y: box.y, width, height: box.height };
		return changeDocument("ofdgoCommitParagraph", item, JSON.stringify(model), boundary,
			() => validateRichText(item, model, width, fonts, tab), true);
	}
	const boundary = { x: box.x, y: box.y, width: box.width, height: box.height };
	if (item.richReflow) boundary.reflow = true;
	if (box.frameWidth !== undefined) Object.assign(boundary, { frameWidth: box.frameWidth, frameOffset: box.frameOffset || 0 });
	return changeDocument("ofdgoSaveRichText", item.draft ? null : item,
		...(item.draft ? [item.index, ""] : []), JSON.stringify(model), boundary,
		() => validateRichText(item, model, box.frameWidth ?? item.textFrame?.width ?? item.width, fonts, tab));
}

function textIndents(item) {
	return [item.leftIndent || 0, item.rightIndent || 0, item.firstLineIndent || 0];
}

async function toggleTextTool() {
	if (!state.editing || !pageCan("insert") || document.body.hasAttribute("data-busy")) return;
	if (canvasEditor.tool === "text") {
		canvasEditor.setTool("");
		return;
	}
	const tab = documentTab(), openSeq = state.openSeq;
	if (!state.textFontInitialized) {
		await initializeTextFont(tab);
		if (!isForegroundDocument(tab) || openSeq !== state.openSeq || !state.editing) return;
	}
	if (!state.textFonts.length) {
		await requestLocalFontsBeforeOpen();
		updateTextFonts(canvasEditor.selected, true);
	}
	if (openSeq !== state.openSeq) return;
	const style = !canvasEditor.selected?.items && canEditObject(canvasEditor.selected, "layoutKnown") ? currentTextStyle() : state.textDefaults;
	const font = state.textFonts[Number(fontPicker.value)];
	state.textDefaults = { type: "TextObject", size: style.size, color: style.color, wrap: style.wrap,
		bold: Boolean(style.bold), italic: Boolean(style.italic), underline: Boolean(style.underline), strikeout: Boolean(style.strikeout), shadow: Boolean(style.shadow), background: style.background || "",
		align: style.align || "left", paragraphHeight: style.paragraphHeight || 0, letterSpacing: style.letterSpacing || 0,
		leftIndent: style.leftIndent || 0, rightIndent: style.rightIndent || 0, firstLineIndent: style.firstLineIndent || 0,
		fontChoice: font && !font.disabled ? font : state.textDefaults.fontChoice };
	state.selectObjects = true;
	pageView.setPan(false);
	canvasEditor.setTool("text");
	canvasEditor.focus();
}

async function beginCanvasText(index, box, surface, page) {
	const tab = documentTab(), state = tab.state;
	let font = state.textDefaults.fontChoice || state.textFonts[Number(fontPicker.value)];
	if ((!font || font.disabled) && !state.textFontInitialized) {
		const seq = state.openSeq;
		await initializeTextFont(tab);
		if (!isForegroundDocument(tab) || seq !== state.openSeq || !surface.isConnected) return;
		font = state.textDefaults.fontChoice || state.textFonts[Number(fontPicker.value)];
	}
	if (!font || font.disabled) {
		setStatus("尚未添加字体");
		el.textFont.focus();
		return;
	}
	const openSeq = state.openSeq;
	tab.editTask = true;
	setBusy(true, "", 0, "", tab);
	try {
		const data = await readTextFont(font, tab);
		if (!isForegroundDocument(tab) || openSeq !== state.openSeq) return;
		const face = new FontFace("ofdgo-draft", data, fontFaceStyle(data));
		await face.load();
		if (!isForegroundDocument(tab) || openSeq !== state.openSeq || !surface.isConnected) return;
		const node = document.createElement("div");
		const item = { ...state.textDefaults, ...box, wrap: Boolean(box.wrap),
			index, page, surface, node, text: "", draft: true, fontData: data };
		const model = { ...richTextModel(item), autoWidth: !box.wrap };
		const key = font.embedded ? font.id.slice(9) : `temp-font-${randomID()}`;
		const embedded = font.embedded && state.doc?.fonts?.some(font => font.id === key && font.embedded);
		model.runs[0].format.font = key;
		canvasEditor.editText(item, face, null, { model, faces: new Map([[key, face]]), fonts: embedded ? [] : [{ key, data }], resources: new Map([[key, data]]) });
	} catch (err) {
		if (isForegroundDocument(tab) && openSeq === state.openSeq) showError(err, false);
	} finally {
		tab.editTask = false;
		setBusy(false, "", 0, "", tab);
	}
}

function editorFonts(item) {
	const fonts = fontManager.editorFonts();
	const embedded = new Map();
	for (const member of item?.items || (item ? [item] : [])) {
		for (const id of member.richText ? member.richText.runs.map(run => run.format.font) : [member.font]) {
			if (!id || embedded.has(id)) continue;
			const font = state.doc?.fonts?.find(font => font.id === id);
			embedded.set(id, { ...documentFontChoice(id), name: font?.fontName || (id === member.font ? member.fontName : "") || id,
				embedded: true, disabled: !canEditObject(member, "textContent") });
		}
	}
	return [...embedded.values(), ...fonts];
}

async function loadEditorFonts(requestPermission = true, tab = documentTab(), waitPending = false) {
	const target = tab.state;
	const tasks = waitPending ? [target.fontCatalogLoading, target.fontFacesLoading].filter(Boolean) : [];
	if (!target.fontCatalogLoading && fontManager.canReadLocal() && !fontManager.catalogLoaded && fontManager.permission !== "denied"
		&& (requestPermission || fontManager.permission === "granted")) {
		target.fontCatalogLoading = (async () => {
			try {
				await fontManager.queryLocal();
				refreshEditorFonts();
				await loadEditorFonts(false, tab);
			} catch (err) {
				if (requestPermission && isForegroundDocument(tab)) setStatus(err?.name === "NotAllowedError" ? "系统字体未授权" : String(err.message || err));
			} finally {
				target.fontCatalogLoading = false;
			}
		})();
		tasks.push(target.fontCatalogLoading);
	}
	if (!target.fontFacesLoading && (fontManager.userFonts.some(font => font.enabled && !font.faces) || fontManager.catalog.some(font => font.blob && !font.menuFamily && !font.metadataFailed))) {
		const wasmSeq = target.wasmSeq;
		const current = () => !tab.closed && !target.wasmExited && target.wasmSeq === wasmSeq;
		target.fontFacesLoading = (async () => {
			try {
				await fontManager.loadFaces((data, transferable) => {
					const transfer = !nativeHost && transferable && ArrayBuffer.isView(data) && data.byteLength ? [data.buffer] : undefined;
					return callTabWASM(tab, "ofdgoFontFaces", data, wasmCallOptions({ priority: 8, background: true, transfer }));
				}, current);
				refreshEditorFonts();
			} finally {
				target.fontFacesLoading = false;
				if (!current() && state.ready && state.editing) loadEditorFonts(false);
			}
		})();
		tasks.push(target.fontFacesLoading);
	}
	await Promise.all(tasks);
}

async function initializeTextFont(tab) {
	const target = tab.state;
	if (target.textFontInitialized) return;
	if (target.textFontInitializing) return target.textFontInitializing;
	const wasmSeq = target.wasmSeq;
	const current = () => !tab.closed && !target.wasmExited && target.wasmSeq === wasmSeq;
	target.textFontInitializing = (async () => {
		await loadEditorFonts(false, tab, true);
		if (!current()) return;
		const font = await fontManager.defaultFont((faces, families) => callTabWASM(tab, "ofdgoFontPreferenceOrder", JSON.stringify({
			faces: faces.map(({ family, fullName, postscriptName, style, names }) => ({ family, fullName, postscriptName, style, names })), families
		})), async (font, text) => callTabWASM(tab, "ofdgoCheckTextFont", await readTextFont(font, tab), text), current);
		if (!current()) return;
		target.textDefaults.fontChoice = font || (fontManager.editorFonts().length ? null : undefined);
		target.textFontInitialized = true;
		if (isForegroundDocument(tab)) refreshEditorFonts();
	})();
	try { await target.textFontInitializing; }
	finally { target.textFontInitializing = null; }
}

function refreshEditorFonts() {
	if (fontPicker.changing) {
		fontPicker.changing.finally(() => { if (!fontPicker.changing) refreshEditorFonts(); });
		return;
	}
	updateTextFonts(canvasEditor.selected, true, true);
}

async function readTextFont(font, tab = documentTab()) {
	const wasmSeq = tab.state.wasmSeq;
	const callWASM = (name, ...args) => {
		if (tab.closed || wasmSeq !== tab.state.wasmSeq) throw new Error("文档已更改");
		return callTabWASM(tab, name, ...args);
	};
	const result = font.embedded ? await callWASM("ofdgoEditorFont", font.id.slice(9))
		: await callWASM("ofdgoFontFace", await fontManager.read(font.file || font), font.index || 0);
	if (tab.closed || wasmSeq !== tab.state.wasmSeq) throw new Error("文档已更改");
	return result.bytes;
}

function updateTextFonts(item, refresh = false, preserve = false, tableStyle = null) {
	if (!canvasEditor.input && item && !item.items && item.type === "TableObject" && item.table) {
		const style = tableStyle || tableController.currentCellStyle(item);
		const id = style?.font || null;
		const key = `table:${item.id}:${id || "mixed"}`;
		if (refresh || state.textFontID !== key) {
			state.textFontID = key;
			state.textFonts = editorFonts(id ? { font: id, fontName: style.fontName || id } : null);
			const mixed = !id;
			fontPicker.setFonts(state.textFonts, mixed ? null : state.textFonts[0], preserve);
			const placeholder = mixed ? "混合" : "";
			if (el.textFont.placeholder !== placeholder) el.textFont.placeholder = placeholder;
		}
		return;
	}
	item = selectedText(item);
	const rich = canvasEditor.input?.rich;
	if (rich) {
		const id = sharedTextFont(rich.selectedRuns().map(run => run.format));
		const key = `rich:${id ?? "mixed"}:${rich.faces.size}`;
		if (refresh || state.textFontID !== key) {
			if (!preserve && document.activeElement === el.textFont && fontPicker.open) return;
			state.textFontID = key;
			state.textFonts = editorFonts(null);
			for (const font of rich.faces.keys()) {
				const choice = rich.choices?.get(font);
				if (choice) state.textFonts = state.textFonts.filter(value => textFontIdentity(value) !== textFontIdentity(choice));
				state.textFonts.unshift({ ...(choice || { ...documentFontChoice(font),
					name: state.doc?.fonts?.find(value => value.id === font)?.fontName || (font === rich.editing.item.font ? rich.editing.item.fontName : "") || font,
					embedded: !rich.imports.has(font) }), richKey: font });
			}
			fontPicker.setFonts(state.textFonts, id === undefined ? null : state.textFonts.find(font => font.richKey === id), preserve);
			const placeholder = id === undefined ? "混合" : "";
			if (el.textFont.placeholder !== placeholder) el.textFont.placeholder = placeholder;
		}
		return;
	}
	const id = item?.type === "TextObject" && !item.draft ? sharedTextFont(textFontRuns(item).map(run => run.format)) : null;
	const chosenKey = canvasEditor.input?.fontChoice ? textFontIdentity(canvasEditor.input.fontChoice) : "";
	const key = item?.items ? `selection:${item.items.map(member => member.id).join(",")}:${id || ""}:${chosenKey}`
		: item?.richText ? `rich:${item.id}:${item.richText.runs.map(run => run.format.font).join(",")}` : `${id || ""}:${chosenKey}`;
	if (refresh || state.textFontID !== key) {
		state.textFontID = key;
		state.textFonts = editorFonts(item?.type === "TextObject" && !item.draft ? item : null);
		const selected = canvasEditor.input?.fontChoice || (id ? state.textFonts[0] : state.textDefaults.fontChoice);
		if (selected && (canvasEditor.input || selected.embedded)
			&& !state.textFonts.some(font => textFontIdentity(font) === textFontIdentity(selected))) {
			state.textFonts.unshift(selected);
		}
		const mixed = (item?.items || item?.richText) && !id && !canvasEditor.input?.fontChoice;
		fontPicker.setFonts(state.textFonts, mixed ? null : selected || (state.textDefaults.fontChoice === null ? null : state.textFonts[0]), preserve);
		const placeholder = mixed ? "混合" : "";
		if (el.textFont.placeholder !== placeholder) el.textFont.placeholder = placeholder;
		if (!id && !item?.items && !item?.richText) state.textDefaults.fontChoice = state.textFonts[Number(fontPicker.value)] || (state.textDefaults.fontChoice === null ? null : undefined);
	}
}

function textFontStyleKey(format) {
	return JSON.stringify([format.font || "", Boolean(format.bold), Boolean(format.italic)]);
}

async function prepareTextFaces(tab, runs, font, key, value, rich) {
	const { openSeq, wasmSeq, doc } = tab.state;
	const current = () => !tab.closed && openSeq === tab.state.openSeq && wasmSeq === tab.state.wasmSeq && doc === tab.state.doc && (!rich || canvasEditor.input === rich.editing);
	const callWASM = (name, ...args) => {
		if (!current()) throw new Error("文档已更改");
		return callTabWASM(tab, name, ...args);
	};
	const choices = new Map(), data = new Map();
	const originals = new Map(runs.map(run => [run.format.font || "", textFontChoice(run.format.font)]));
	const add = font => { if (font && !font.disabled && !choices.has(textFontIdentity(font))) choices.set(textFontIdentity(font), { ...font }); };
	if (font) add(font);
	if (rich) for (const id of rich.faces.keys()) add({ ...textFontChoice(id), richKey: id });
	for (const original of originals.values()) add(original);
	for (const font of tab.state.doc?.fonts || []) if (font.embedded || font.status === "matched") add(documentFontChoice(font.id));
	for (const font of fontManager.editorFonts()) add(font);
	const read = async choice => {
		const id = textFontIdentity(choice);
		if (!data.has(id)) data.set(id, choice.richKey && (rich?.imports.get(choice.richKey) || rich?.resources.get(choice.richKey)) || await readTextFont(choice, tab));
		if (!current()) throw new Error("文档已更改");
		return data.get(id);
	};
	const candidates = [...choices.values()];
	for (const choice of candidates) {
		if (choice.menuFamily || ![...originals.values()].some(font => textFontIdentity(font || {}) === textFontIdentity(choice)) && (!font || textFontIdentity(choice) !== textFontIdentity(font))) continue;
		try {
			const [metadata] = await callWASM("ofdgoFontFaces", await read(choice));
			if (metadata) Object.assign(choice, metadata, { index: choice.index });
		} catch (error) {
			if (!current() || !font || textFontIdentity(choice) === textFontIdentity(font)) throw error;
		}
	}
	const groups = await groupTextFonts(candidates, tab), changes = new Map(), prepared = new Map();
	for (const run of runs) {
		const from = { font: run.format.font || "", bold: Boolean(run.format.bold), italic: Boolean(run.format.italic) };
		const original = choices.get(textFontIdentity(originals.get(from.font) || {}));
		const target = font ? choices.get(textFontIdentity(font)) : original;
		if (!target) throw new Error("字体不可用");
		const bold = key === "bold" ? value : Boolean(from.bold || original?.bold);
		const italic = key === "italic" ? value : Boolean(from.italic || original?.italic);
		const group = groups.find(group => group.includes(candidates.indexOf(target))).map(index => candidates[index]);
		let { index } = await callWASM("ofdgoFontMenu", JSON.stringify({ faces: group.map(({ bold, italic }) => ({ bold, italic })), bold, italic }));
		if (index < 0 && font) index = group.indexOf(target);
		if (index < 0) throw new Error("此字体没有对应款式");
		const selected = group[index], identity = textFontIdentity(selected);
		if (!prepared.has(identity)) prepared.set(identity, { choice: selected, key: selected.richKey || (selected.embedded ? selected.id.slice(9) : `temp-font-${randomID()}`), data: await read(selected), text: "" });
		const entry = prepared.get(identity);
		entry.text += run.text;
		changes.set(textFontStyleKey(from), { from, to: { font: entry.key,
			bold: !key && selected.bold && bold ? from.bold : Boolean(bold || selected.bold),
			italic: !key && selected.italic && italic ? from.italic : Boolean(italic || selected.italic) } });
	}
	for (const entry of prepared.values()) {
		try { await callWASM("ofdgoCheckTextFont", entry.data, entry.text); }
		catch (error) {
			if (!error.missingGlyphs || !entry.choice.embedded) throw error;
			const id = entry.choice.richKey || entry.choice.id?.slice(9);
			const recovered = await recoverEmbeddedFont(tab, id, entry.text, rich?.editing?.item || canvasEditor.selected);
			if (!recovered || !current()) throw error;
			entry.data = recovered.data;
			entry.choice = { ...recovered.choice, richKey: entry.key };
		}
		if (!current()) throw new Error("文档已更改");
		if (rich) entry.face = await new FontFace(`ofdgo-edit-font-${randomID()}`, entry.data, fontFaceStyle(entry.data)).load();
	}
	return { changes: [...changes.values()], prepared: [...prepared.values()], fonts: [...prepared.values()].filter(entry => !entry.choice.embedded).map(({ key, data, text }) => ({ key, data, text })) };
}

function changeTextFont() {
	const font = state.textFonts[Number(fontPicker.value)];
	if (font && !font.disabled) return changeTextFace(font);
}

async function changeTextFace(font, key, value) {
	const tab = documentTab(), state = tab.state;
	const openSeq = state.openSeq;
	const item = selectedText(canvasEditor.selected);
	if (!state.ready || document.body.hasAttribute("data-busy")) return false;
	const editing = canvasEditor.input;
	const current = () => isForegroundDocument(tab) && openSeq === state.openSeq && canvasEditor.input === editing;
	if (!editing && canvasEditor.selected?.type === "TableObject" && !canvasEditor.selected.items) {
		const targetTable = canvasEditor.selected;
		if (key === "bold" || key === "italic") {
			const saved = await tableController.formatCells(targetTable, { [key]: Boolean(value) });
			if (!saved && isForegroundDocument(tab)) updateTextFonts(canvasEditor.selected, true);
			return saved;
		}
		if (!font || font.disabled) return false;
		const embeddedID = font.embedded ? font.id.slice(9) : "";
		if (embeddedID && state.doc?.fonts?.some(f => f.id === embeddedID && f.embedded)) {
			const saved = await tableController.formatCells(targetTable, { font: embeddedID });
			if (!saved && isForegroundDocument(tab)) updateTextFonts(canvasEditor.selected, true);
			return saved;
		}
		const busy = {};
		tab.editTask = busy;
		setBusy(true, "", 0, "", tab);
		let data = null;
		try {
			data = await readTextFont(font, tab);
		} catch (error) {
			if (current()) {
				updateTextFonts(canvasEditor.selected, true);
				showError(error, false);
			}
			return false;
		} finally {
			if (tab.editTask === busy) { tab.editTask = false; setBusy(false, "", 0, "", tab); }
		}
		if (!current() || canvasEditor.selected !== targetTable) {
			if (isForegroundDocument(tab)) updateTextFonts(canvasEditor.selected, true);
			return false;
		}
		const saved = await tableController.formatCells(targetTable, {}, data);
		if (!saved && isForegroundDocument(tab)) updateTextFonts(canvasEditor.selected, true);
		return saved;
	}
	if (!editing && !item) {
		const source = font || state.textDefaults.fontChoice;
		const bold = key === "bold" ? value : Boolean(state.textDefaults.bold), italic = key === "italic" ? value : Boolean(state.textDefaults.italic);
		let selected = source;
		if (source?.familyKey && (key || bold || italic)) {
			const busy = {};
			tab.editTask = busy;
			setBusy(true, "", 0, "", tab);
			try {
				const available = source.embedded ? (state.doc?.fonts || []).filter(font => font.embedded || font.status === "matched").map(font => documentFontChoice(font.id)) : fontManager.editorFonts();
				const fonts = [source, ...available.filter(font => textFontIdentity(font) !== textFontIdentity(source))].filter(font => font.familyKey === source.familyKey && textFontSource(font) === textFontSource(source));
				const groups = await groupTextFonts(fonts, tab);
				if (!current()) return false;
				const index = fonts.findIndex(choice => textFontIdentity(choice) === textFontIdentity(source));
				const faces = (groups.find(group => group.includes(index)) || []).map(index => fonts[index]);
				const result = await callTabWASM(tab, "ofdgoFontMenu", JSON.stringify({ faces: faces.map(({ bold, italic }) => ({ bold, italic })), bold, italic }));
				if (!current()) return false;
				selected = faces[result.index] || (font ? source : null);
				if (!selected) throw new Error("此字体没有对应款式");
			} catch (error) {
				if (current()) showError(error, false);
				return false;
			} finally {
				if (tab.editTask === busy) { tab.editTask = false; setBusy(false, "", 0, "", tab); }
			}
		}
		state.textDefaults.fontChoice = selected;
		state.textDefaults.bold = Boolean(bold || selected?.bold);
		state.textDefaults.italic = Boolean(italic || selected?.italic);
		updateTextFonts(null, true);
		updateObjectControls(null);
		return true;
	}
	if (!editing && item?.type === "TextObject") {
		if (!key && font?.embedded && textFontRuns(item).every(run => run.format.font === font.id.slice(9))) return true;
		const reflow = Boolean(key && !canEditObject(item, "layoutKnown"));
		if (!canEditObject(item, "replaceFont") || reflow && !await confirmTextReflow(item)) return false;
		const saved = Boolean(await changeDocument("ofdgoStyleTextFonts", { ...item, id: (item.items || [item]).map(member => member.id) }, async () => {
			const result = await prepareTextFaces(tab, textFontRuns(item), font, key, value);
			return { changes: JSON.stringify(result.changes), fonts: result.fonts, reflow };
		}));
		if (isForegroundDocument(tab)) updateTextFonts(canvasEditor.selected, true);
		return saved;
	}
	if (!editing || editing.composing) return false;
	if (editing.item.selectionIDs || editing.source && !editing.rich && !key) {
		if (key || !font || font.disabled) return false;
		const task = (async () => {
			const busy = {};
			tab.editTask = busy;
			setBusy(true, "", 0, "", tab);
			try {
				const sameEmbedded = !editing.item.selectionIDs && font.embedded && font.id?.slice(9) === editing.item.font;
				const data = sameEmbedded && editing.fontResource ? editing.fontResource
					: sameEmbedded ? (await callTabWASM(tab, "ofdgoEditorFont", editing.item.font, !canEditObject(editing.item, "layoutKnown"), editing.item.index, editing.item.id)).bytes
					: await readTextFont(font, tab);
				if (!current() || editing.composing || editing.saving) return false;
				const face = await new FontFace(`ofdgo-selection-${randomID()}`, data, fontFaceStyle(data)).load();
				if (!current() || editing.composing || editing.saving) return false;
				canvasEditor.setTextStyle({ face, fontData: sameEmbedded ? null : data, fontChoice: font });
				updateTextFonts(canvasEditor.selected, true);
				updateObjectControls(canvasEditor.selected, true);
				return true;
			} catch (error) {
				if (current()) { updateTextFonts(canvasEditor.selected, true); showError(error, false); }
				return false;
			} finally {
				if (tab.editTask === busy) { tab.editTask = false; setBusy(false, "", 0, "", tab); }
			}
		})();
		editing.fontTask = task;
		try { return await task; }
		finally { if (editing?.fontTask === task) editing.fontTask = null; }
	}
	const task = (async () => {
		try {
			if (!await ensureRichInput() || !current()) return false;
			const rich = editing.rich;
			rich.remember();
			const [selStart, selEnd] = rich.selection();
			let replaceFontID = "";
			if (!key && font && selStart === selEnd) {
				const missingID = editing.missingGlyphs?.fontID;
				if (missingID && rich.model.runs.some(run => run.format.font === missingID)) {
					replaceFontID = missingID;
				} else if (!font.embedded) {
					const caretFont = rich.typing.font;
					if (caretFont && !rich.imports.has(caretFont) && rich.model.runs.some(run => run.format.font === caretFont)) {
						const caretChoice = textFontChoice(caretFont);
						if (fontAliasesIntersect(fontChoiceAliases(caretChoice), fontChoiceAliases(font))) {
							replaceFontID = caretFont;
						}
					}
				}
			}
			const runs = replaceFontID
				? rich.model.runs.filter(run => run.format.font === replaceFontID)
				: rich.selectedRuns();
			const before = rich.model.runs, caret = rich.selection().join();
			const busy = {};
			tab.editTask = busy;
			setBusy(true, "", 0, "", tab);
			try {
				const result = await prepareTextFaces(tab, runs, font, key, value, rich);
				if (!current() || rich.model.runs !== before || rich.selection().join() !== caret || editing.composing || editing.saving) return false;
				for (const entry of result.prepared) {
					const previous = rich.faces.get(entry.key);
					rich.faces.set(entry.key, entry.face);
					if (previous && ![...rich.faces.values()].includes(previous)) document.fonts.delete(previous);
					if (!entry.choice.embedded) rich.imports.set(entry.key, entry.data);
					else rich.resources.set(entry.key, entry.data);
					rich.choices.set(entry.key, entry.choice);
					document.fonts.add(entry.face);
				}
				const mapping = new Map(result.changes.map(change => [textFontStyleKey(change.from), change.to]));
				const applyFormat = format => ({ ...format, ...mapping.get(textFontStyleKey(format)) });
				if (replaceFontID) rich.applyToFont(replaceFontID, applyFormat);
				else rich.apply(applyFormat);
				if (item?.draft && font && !font.richKey) state.textDefaults.fontChoice = font;
				updateTextFonts(canvasEditor.selected, true);
				updateObjectControls(canvasEditor.selected);
				return true;
			} finally {
				if (tab.editTask === busy) { tab.editTask = false; setBusy(false, "", 0, "", tab); }
			}
		} catch (error) {
			if (current()) { updateTextFonts(canvasEditor.selected, true); showError(error, false); }
			return false;
		}
	})();
	if (editing) editing.fontTask = task;
	try { return await task; }
	finally { if (editing?.fontTask === task) editing.fontTask = null; }
}

async function normalizeImageBytes(file) {
	const type = (file.type || "").toLowerCase();
	const name = (file.name || "").toLowerCase();
	if (type === "image/webp" || type === "image/gif" || /\.(webp|gif)$/.test(name)) {
		const source = file instanceof Blob
			? file
			: new Blob([await file.arrayBuffer()], { type: type || (name.endsWith(".gif") ? "image/gif" : "image/webp") });
		const bitmap = await createImageBitmap(source);
		try {
			const canvas = document.createElement("canvas");
			canvas.width = bitmap.width;
			canvas.height = bitmap.height;
			canvas.getContext("2d").drawImage(bitmap, 0, 0);
			const blob = await new Promise((resolve, reject) => canvas.toBlob(result => result ? resolve(result) : reject(new Error("图片转换失败")), "image/png"));
			return new Uint8Array(await blob.arrayBuffer());
		} finally {
			bitmap.close();
		}
	}
	return new Uint8Array(await file.arrayBuffer());
}

async function insertObject(event) {
	event.preventDefault();
	const tab = documentTab(), state = tab.state;
	const callWASM = (name, ...args) => callTabWASM(tab, name, ...args);
	if (!state.editing || document.body.hasAttribute("data-busy") || el.insertSubmit.disabled) {
		return;
	}
	if (tab.lightEditTask || tab.lightEditPromise || tab.lightEditQueue) {
		await waitLightEdit(tab);
		if (tab.closed || tab.state !== state || !isForegroundDocument(tab) || !state.editing || document.body.hasAttribute("data-busy") || !el.insertPanel.open || el.insertSubmit.disabled) return;
	}
	let openSeq = state.openSeq;
	let item = state.insertObject;
	if (item && typeof item.index === "number" && typeof item.id === "string" && pageView.pageShell(item.index)?.classList.contains("rendered")) {
		const latest = canvasEditor.pageItem(item.index, item.id);
		if (!latest || Boolean(latest.scoped) !== Boolean(item.scoped) || (latest.parent || "") !== (item.parent || "")) {
			el.insertPanel.close();
			return;
		}
		item = state.insertObject = latest;
	}
	const before = editorLocation(), revision = state.editorInfo.revision;
	const originalDocument = state.doc;
	const previous = originalDocument.pages?.[state.pageIndex];
	const scrollLeft = el.viewerPanel.scrollLeft, scrollTop = el.viewerPanel.scrollTop;
	const file = el.insertImage.files[0], fit = el.insertFit.value;
	const index = item?.index ?? state.pageIndex;
	const page = state.doc.pages[index];
	if (!page) return;
	const x = Math.min(20, page.width / 10);
	const y = Math.min(20, page.height / 10);
	el.insertStatus.textContent = "";
	tab.editTask = true;
	setBusy(true, "", 0, "", tab);
	try {
		const data = await normalizeImageBytes(file);
		if (!isForegroundDocument(tab) || openSeq !== state.openSeq) {
			return;
		}
		const doc = item?.scoped
			? await callWASM("ofdgoChangeCompositeObjects", item.index, objectParent(item), [item.id], "image", data)
			: item ? await callWASM("ofdgoReplaceImage", item.index, item.id, data, fit)
			: await callWASM("ofdgoInsertImage", index, data, x, y, page.width - x * 2);
		if (tab.closed || state.doc !== originalDocument || state.editorInfo?.revision !== revision) return;
		if (!isForegroundDocument(tab) || openSeq !== state.openSeq) {
			const foreground = isForegroundDocument(tab);
			documentDialogs.closeFor(tab, el.insertPanel);
			if (!item) documentDialogs.closeFor(tab, resourceElements.Panel);
			if (!foreground) {
				state.insertObject = null;
				releaseNative(file);
			}
			state.doc = doc;
			state.editorInfo = {revision: doc.revision, canUndo: doc.canUndo, canRedo: doc.canRedo,
				pageCapabilities: doc.pageCapabilities, editWarnings: doc.editWarnings || []};
			state.dirty = state.encryptionDirty || doc.revision !== state.savedRevision;
			clearTabPageCaches(state);
			await refreshDocumentTab(tab);
			return;
		}
		el.insertPanel.close();
		if (!item && resourceElements.Panel.open) resourceElements.Panel.close();
		if (item && doc.revision === state.editorInfo?.revision) {
			if (!canvasEditor.input && !formDialogOpen()) canvasEditor.focus();
			return;
		}
		setEditorInfo(doc);
		canvasEditor.pendingSelection = item ? null : { index, ids: doc.selectedIDs };
		state.selectObjects = true;
		pageView.setPan(false);
		const oldPage = originalDocument.pages?.[index], newPage = doc.pages?.[index];
		const multiPageAllChanged = Boolean(doc.changes?.all) && doc.pageCount > 1;
		const inPlace = !multiPageAllChanged && !doc.resynchronized && Boolean(oldPage && newPage && oldPage.id === newPage.id && oldPage.width === newPage.width && oldPage.height === newPage.height && pageView.pageShell(index));
		if (inPlace) {
			await refreshEditorPage(doc, index, openSeq, false, { inPlace: true });
		} else if (multiPageAllChanged) {
			openSeq = advanceDocumentSequence(true);
			const samePage = previous ? pageIndexByID(doc.pages, previous.id) : -1;
			const targetPage = samePage < 0 ? Math.min(state.pageIndex, doc.pageCount - 1) : samePage;
			const target = doc.pages[targetPage];
			const keepScroll = Boolean(previous && target && target.id === previous.id && targetPage === state.pageIndex
				&& target.width === previous.width && target.height === previous.height);
			const selection = item
				? { index: item.index, ids: doc.selectedIDs?.length ? doc.selectedIDs : [item.id] }
				: { index, ids: doc.selectedIDs };
			await openDocument({ doc, openSeq, skipAutoFonts: true, pageIndex: targetPage, fitMode: state.fitMode, scale: state.scale,
				keepPreview: true, clearSelection: false, selection,
				previewScroll: keepScroll ? { scrollLeft, scrollTop } : null });
		} else {
			openSeq = advanceDocumentSequence(true);
			await refreshEditorPage(doc, index, openSeq);
		}
		if (isForegroundDocument(tab) && openSeq === state.openSeq) {
			rememberEditorView(before, revision);
			if (!canvasEditor.input && !formDialogOpen()) canvasEditor.focus();
		}
	} catch (err) {
		if (isForegroundDocument(tab) && openSeq === state.openSeq) {
			if (el.insertPanel.open) {
				el.insertStatus.textContent = err.message;
			} else {
				showError(err, false);
			}
		}
	} finally {
		tab.editTask = false;
		setBusy(false, "", 0, "", tab);
	}
}

function displayPoints(length) {
	return Number((length * 72 / 25.4).toPrecision(6));
}

function pointsMillimeters(points, original) {
	return original !== undefined && Math.abs(points - displayPoints(original)) < 1e-4 ? original : points * 25.4 / 72;
}

function inputMillimeters(input, original) {
	return pointsMillimeters(Number(input.value), original);
}

async function changeTextAlignment(align) {
	const editing = canvasEditor.input, tab = documentTab();
	if (!state.ready || state.exporting || document.body.hasAttribute("data-busy") || editing?.composing || editing?.saving || !align) return;
	if (textAlignButtons.some(button => button.dataset.textAlign === align && button.getAttribute("data-pressed") === "true")) return;
	const sequence = editing ? editing.alignSequence = (editing.alignSequence || 0) + 1 : 0;
	try {
		if (editing) {
			if (!editing.rich && !editing.item.draft && !await confirmTextReflow(editing.item)) return;
			if (!await ensureRichInput(!canEditObject(editing.item, "layoutKnown")) || !isForegroundDocument(tab) || canvasEditor.input !== editing || editing.alignSequence !== sequence) return;
			editing.rich.align(align);
		} else if (canvasEditor.selected?.type === "TableObject" && !canvasEditor.selected.items) {
			await tableController.formatCells(canvasEditor.selected, { align });
		} else await saveTextParagraphs(currentTextStyle(), { align });
	} catch (error) {
		if (isForegroundDocument(tab) && canvasEditor.input === editing && (!editing || editing.alignSequence === sequence)) showError(error, false);
	} finally {
		if (isForegroundDocument(tab)) updateObjectControls(canvasEditor.selected, true);
	}
}

async function saveTextParagraphs(item, patch) {
	if (!Object.keys(patch).length) return true;
	if (item === state.textDefaults) {
		Object.assign(item, patch);
		return true;
	}
	const owner = documentTab();
	if (!await confirmTextReflow(item) || !isForegroundDocument(owner)) return false;
	return changeDocument("ofdgoLayoutTexts", item, JSON.stringify(patch));
}

async function changeParagraph(wrap, changed) {
	const item = currentTextStyle(), tab = documentTab();
	if (canvasEditor.input) {
		const patch = wrap !== undefined ? { wrap: Boolean(wrap) } : {};
		for (const [input, key, original] of [[el.textLineHeight, "lineHeight", item.paragraphHeight], [el.textSpacing, "letterSpacing", item.letterSpacing]]) {
			if (key !== changed) continue;
			if (!input.checkValidity()) { updateObjectControls(item, true); return false; }
			if (input.value !== "" || original !== undefined) patch[key] = inputMillimeters(input, original || 0);
		}
		return changeInputParagraph(patch);
	}
	if (document.body.hasAttribute("data-busy") || item.draft) return false;
	const patch = wrap !== undefined ? { wrap: Boolean(wrap) } : {};
	for (const [input, key, original] of [[el.textLineHeight, "lineHeight", item.paragraphHeight], [el.textSpacing, "letterSpacing", item.letterSpacing]]) {
		if (key !== changed) continue;
		if (!input.checkValidity()) { updateObjectControls(item, true); return false; }
		patch[key] = inputMillimeters(input, original || 0);
	}
	let saved = true;
	if (item === state.textDefaults) {
		if (patch.lineHeight !== undefined) item.paragraphHeight = patch.lineHeight;
		if (patch.letterSpacing !== undefined) item.letterSpacing = patch.letterSpacing;
		if (patch.wrap !== undefined) item.wrap = patch.wrap;
	} else if (item.isTable && canvasEditor.selected?.type === "TableObject") {
		saved = Boolean(await tableController.formatCells(canvasEditor.selected, patch));
	} else saved = Boolean(await saveTextParagraphs(item, patch));
	if (isForegroundDocument(tab)) updateObjectControls(canvasEditor.selected, true);
	return saved;
}

async function changeInputParagraph(patch) {
	const editing = canvasEditor.input, tab = documentTab();
	if (!editing || editing.item.selectionIDs || editing.composing || editing.saving || document.body.hasAttribute("data-busy")) return false;
	try {
		if (!await ensureRichInput() || canvasEditor.input !== editing || !isForegroundDocument(tab)) return false;
		editing.rich.paragraph(patch);
		return true;
	} catch (error) {
		if (canvasEditor.input === editing && isForegroundDocument(tab)) showError(error, false);
		return false;
	}
}

async function changeTextStyle(color) {
	const item = currentTextStyle(), tab = documentTab();
	if (!state.ready || state.exporting || document.body.hasAttribute("data-busy")) {
		return false;
	}
	const sizePoints = color ? null : parseTextSizePoints(el.textSize.value);
	if (!color && (sizePoints === null ? item.size !== undefined : !Number.isFinite(sizePoints))) {
		showError(new Error("字号无效"), false);
		updateObjectControls(item, true);
		return false;
	}
	const size = color || sizePoints === null ? item.size : pointsMillimeters(sizePoints, item.size);
	const selectedColor = el.textColor.value;
	const fill = color && selectedColor !== item.color ? selectedColor : null;
	if (canvasEditor.input) {
		const editing = canvasEditor.input;
		if (editing.item.selectionIDs) {
			if (!color && (sizePoints === null || !(size > 0))) {
				updateObjectControls(canvasEditor.selected, true);
				return false;
			}
			canvasEditor.setTextStyle(color ? { color: selectedColor } : { size });
			updateObjectControls(canvasEditor.selected, true);
			return true;
		}
		if (!color && sizePoints === null) {
			updateObjectControls(canvasEditor.selected, true);
			return true;
		}
		try {
			if (!await ensureRichInput() || !isForegroundDocument(tab) || editing && canvasEditor.input !== editing) {
				if (isForegroundDocument(tab)) updateObjectControls(canvasEditor.selected, true);
				return false;
			}
		} catch (error) {
			if (isForegroundDocument(tab) && (!editing || canvasEditor.input === editing)) showError(error, false);
			if (isForegroundDocument(tab)) updateObjectControls(canvasEditor.selected, true);
			return false;
		}
		canvasEditor.setTextStyle(color ? { color: selectedColor } : { size });
		updateObjectControls(canvasEditor.selected, true);
		return true;
	}
	if (item.isTable && canvasEditor.selected?.type === "TableObject") {
		if (!color && (sizePoints === null || size === item.size)) {
			updateObjectControls(canvasEditor.selected, true);
			return true;
		}
		const saved = Boolean(await tableController.formatCells(canvasEditor.selected, color ? { color: selectedColor } : { size }));
		if (isForegroundDocument(tab)) updateObjectControls(canvasEditor.selected, true);
		return saved;
	}
	if (item.richText) {
		if (!color && (sizePoints === null || size === item.size)) {
			updateObjectControls(canvasEditor.selected, true);
			return true;
		}
		const saved = Boolean(await changeDocument("ofdgoFormatText", item, JSON.stringify(color ? { color: selectedColor } : { size })));
		if (isForegroundDocument(tab)) updateObjectControls(canvasEditor.selected, true);
		return saved;
	}
	if (item?.scoped && color) {
		let saved = true;
		if (color && fill !== null && canEditObject(item, "paint")) {
			saved = Boolean(await changeDocument("ofdgoCompositeTextColor", item, fill));
		}
		if (isForegroundDocument(tab)) updateObjectControls(canvasEditor.selected, true);
		return saved;
	}
	if (item.items) {
		if (color ? !canEditObject(item, "paint") : !canEditObject(item, "layoutKnown") || !canEditObject(item, "reflow")) {
			updateObjectControls(canvasEditor.selected, true);
			return false;
		}
		if (!color && sizePoints === null) {
			updateObjectControls(canvasEditor.selected, true);
			return true;
		}
		let saved = true;
		if (size !== item.size || fill !== null) {
			saved = Boolean(await changeDocument("ofdgoStyleText", { ...item, id: item.items.map(member => member.id) }, null, color ? 0 : size, fill));
		}
		if (isForegroundDocument(tab)) updateObjectControls(canvasEditor.selected, true);
		return saved;
	}
	if (item === state.textDefaults) {
		item.size = size;
		if (fill !== null) item.color = fill;
		updateObjectControls(canvasEditor.selected, true);
		return true;
	}
	let saved = true;
	if (size !== item.size || fill !== null) {
		if (color ? !canEditObject(item, "paint") : !await confirmTextReflow(item)) {
			if (isForegroundDocument(tab)) updateObjectControls(canvasEditor.selected, true);
			return false;
		}
		if (!isForegroundDocument(tab)) return false;
		saved = Boolean(await changeDocument("ofdgoUpdateText", item, color ? null : item.text, null, size, fill)) && isForegroundDocument(tab);
	}
	if (isForegroundDocument(tab)) updateObjectControls(canvasEditor.selected, true);
	return saved;
}

function shapePaintPressed(button) {
	return button.getAttribute("data-pressed") === "true";
}

function shapePaintMixed(button) {
	return button.getAttribute("data-pressed") === "mixed";
}

function setShapePaintState(button, state) {
	button.setAttribute("data-pressed", state);
}

function syncColorIndicator(input) {
	const tableContext = Boolean(canvasEditor.input?.item?.tableCell || canvasEditor.selected && !canvasEditor.selected.items && canvasEditor.selected.type === "TableObject" && canvasEditor.selected.table);
	if (input === el.textColor) el.textColorButton.style.setProperty("--text-color", textColorChoice);
	else if (input === textBackground) el.textHighlight.style.setProperty("--highlight-color", input.dataset.mixed ? textBackgroundChoice : input.value);
	else if (input === el.shapeFillColor) {
		if (tableContext && input.dataset.mixed) el.shapeFill.style.removeProperty("--paint-color");
		else el.shapeFill.style.setProperty("--paint-color", input.dataset.mixed ? shapeFillColorChoice : input.value);
	} else if (input === el.shapeStrokeColor) {
		if (tableContext && input.dataset.mixed) el.shapeStroke.style.removeProperty("--paint-color");
		else el.shapeStroke.style.setProperty("--paint-color", input.dataset.mixed ? shapeStrokeColorChoice : input.value);
	}
}

function shapeStyle() {
	return { fill: shapePaintPressed(el.shapeFill), fillColor: shapeFillColorChoice,
		stroke: shapePaintPressed(el.shapeStroke), strokeColor: shapeStrokeColorChoice,
		lineWidth: Number(el.shapeWidth.value) * 25.4 / 72 };
}

function selectedPath(item) {
	if (!item?.items) return item?.type === "PathObject" ? item : null;
	if (!item.items.every(member => member.type === "PathObject")) return null;
	const path = { ...item, type: "PathObject", shape: item.items.every(member => lineShape(member.shape)) ? "line" : "" };
	for (const key of ["fill", "stroke", "fillColor", "strokeColor", "lineWidth"]) {
		const value = item.items[0][key];
		path[key] = item.items.every(member => member[key] === value) ? value : undefined;
	}
	return path;
}

async function changeShapeStyle({ target }) {
	const item = selectedPath(canvasEditor.selected), tab = documentTab();
	if (!state.editing || state.exporting || document.body.hasAttribute("data-busy")) {
		return false;
	}
	const tableEditing = Boolean(canvasEditor.input?.item?.tableCell);
	const isTableSelected = Boolean(canvasEditor.selected?.type === "TableObject" && !canvasEditor.selected.items);
	if (tableEditing || isTableSelected) {
		const isInputTarget = target === el.shapeFillColor || target === el.shapeStrokeColor || target === el.shapeWidth;
		const snapshotValue = isInputTarget ? target.value : undefined;
		const openSeq = tab.state.openSeq;
		if (hasPendingCanvasEdit() && !await commitPendingEdit(tab, { requireEditing: true })) return false;
		await waitLightEdit(tab);
		if (!isForegroundDocument(tab) || openSeq !== tab.state.openSeq || !tab.state.editing || tab.state.exporting || document.body.hasAttribute("data-busy")) return false;
		if (!tableController.activeItem()) return false;
		const res = tableController.handleShapeStyle(target, snapshotValue);
		return res !== null ? Boolean(await res) : false;
	}
	const toggleValue = target === el.shapeFill || target === el.shapeStroke ? !shapePaintPressed(target) : null;
	if (canvasEditor.selected && (!item || !canEditObject(item, "paint"))) return false;
	if (target === el.shapeWidth && (!el.shapeWidth.checkValidity() || Number(el.shapeWidth.value) <= 0)) {
		el.shapeWidth.value = item ? item.lineWidth === undefined ? "" : String(displayPoints(item.lineWidth)) : shapeWidthDefault;
		return false;
	}
	const propSeq = target ? target._propSeq = (target._propSeq || 0) + 1 : 0;
	if (item && (tab.lightEditTask || tab.lightEditQueue)) {
		const wasmSeq = state.wasmSeq, sessionSeq = state.sessionSeq;
		await waitLightEdit(tab);
		if (tab.closed || !isForegroundDocument(tab) || !state.editing || state.wasmSeq !== wasmSeq || state.sessionSeq !== sessionSeq || document.body.hasAttribute("data-busy")) return false;
		if (target && target._propSeq !== propSeq) return false;
	}
	const currentItem = item ? selectedPath(canvasEditor.selected) : null;
	if (item && (!currentItem || !canEditObject(currentItem, "paint"))) return false;
	let saved = true;
	if (currentItem) {
		const enableFill = target === el.shapeFillColor && currentItem.fill !== true;
		const enableStroke = target === el.shapeStrokeColor && currentItem.stroke !== true;
		const values = [el.shapeFill, el.shapeFillColor, el.shapeStroke, el.shapeStrokeColor, el.shapeWidth].map(input => {
			if (input === el.shapeFill && enableFill) return true;
			if (input === el.shapeStroke && enableStroke) return true;
			if (input !== target) return null;
			if (input === el.shapeFill || input === el.shapeStroke) return toggleValue;
			return input === el.shapeWidth ? inputMillimeters(input, currentItem.lineWidth) : input.value;
		});
		const propKey = target === el.shapeFill ? "fill" : target === el.shapeFillColor ? "fillColor" : target === el.shapeStroke ? "stroke" : target === el.shapeStrokeColor ? "strokeColor" : target === el.shapeWidth ? "lineWidth" : "";
		const propValue = values[[el.shapeFill, el.shapeFillColor, el.shapeStroke, el.shapeStrokeColor, el.shapeWidth].indexOf(target)];
		if (!enableFill && !enableStroke && propKey && currentItem[propKey] !== undefined && propValue !== null && currentItem[propKey] === propValue) {
			if (isForegroundDocument(tab)) updateDrawingControls();
			return true;
		}
		saved = Boolean(await changeDocument("ofdgoUpdatePathStyle", { ...currentItem, id: (currentItem.items || [currentItem]).map(member => member.id) }, ...values));
		if (!isForegroundDocument(tab)) return false;
		updateObjectControls(canvasEditor.selected, true);
	} else {
		if (target === el.shapeFill) shapeFillDefault = toggleValue;
		else if (target === el.shapeStroke) shapeStrokeDefault = toggleValue;
		else if (target === el.shapeFillColor) shapeFillDefault = true;
		else if (target === el.shapeStrokeColor) shapeStrokeDefault = true;
		if (!shapeFillDefault && !shapeStrokeDefault) shapeStrokeDefault = true;
		setShapePaintState(el.shapeFill, String(shapeFillDefault));
		setShapePaintState(el.shapeStroke, String(shapeStrokeDefault));
		if (target === el.shapeWidth && el.shapeWidth.value !== "" && el.shapeWidth.checkValidity() && Number(el.shapeWidth.value) > 0) {
			shapeWidthDefault = String(Number(el.shapeWidth.value));
		}
		el.shapeWidth.value = shapeWidthDefault;
	}
	if (isForegroundDocument(tab)) updateDrawingControls();
	return saved;
}

function activateDrawingTool(tool) {
	if (!state.editing || document.body.hasAttribute("data-busy")) return;
	state.selectObjects = true;
	pageView.setPan(false);
	canvasEditor.setTool(tool);
	canvasEditor.focus();
}

function toggleDrawingTool(tool) {
	if (!state.editing || document.body.hasAttribute("data-busy")) return;
	activateDrawingTool(canvasEditor.tool === tool ? "" : tool);
}

function updateDrawingControls() {
	const tool = canvasEditor.tool;
	const selected = canvasEditor.selected;
	const isTable = Boolean(selected && !selected.items && selected.type === "TableObject" && selected.table);
	const path = isTable ? null : selectedPath(selected);
	el.insertTextButton.setAttribute("data-pressed", String(tool === "text"));
	const line = lineShape(tool) || tool.startsWith("pen-") || !tool && lineShape(path?.shape);
	if (!isTable) {
		if (line) {
			setShapePaintState(el.shapeFill, "false");
			setShapePaintState(el.shapeStroke, "true");
		} else if (!path && !shapePaintPressed(el.shapeFill) && !shapePaintPressed(el.shapeStroke)) {
			setShapePaintState(el.shapeStroke, "true");
		}
	}
	const disabled = !state.editing || !state.ready || state.exporting;
	el.arrowButton.disabled = el.arrowTool.disabled = disabled || !pageCan("insert");
	el.arrowButton.setAttribute("data-pressed", String(tool === "arrow" || tool === "double-arrow"));
	el.arrowTool.dataset.activeValue = !tool && lineShape(path?.shape) ? path.shape : arrowToolMode;
	el.shapeButton.disabled = el.shapeTool.disabled = el.arrowTool.disabled;
	el.shapeButton.setAttribute("data-pressed", String(tool === "rectangle" || tool === "ellipse"));
	el.shapeTool.dataset.activeValue = shapeToolMode;
	el.insertTableButton.disabled = el.arrowTool.disabled;
	el.penButton.disabled = el.penTool.disabled = el.arrowTool.disabled;
	el.penButton.setAttribute("data-pressed", String(tool.startsWith("pen-")));
	el.penTool.dataset.activeValue = penToolMode;
	el.annotationTool.disabled = disabled;
	el.annotationTool.dataset.activeValue = tool.startsWith("annotation:") ? tool.slice("annotation:".length) : "";
	el.drawLineButton.disabled = disabled || !pageCan("insert");
	el.drawLineButton.setAttribute("data-pressed", String(tool === "line"));
	el.eraseButton.disabled = el.eraseMode.disabled = disabled;
	el.eraseButton.setAttribute("data-pressed", String(tool.startsWith("erase-")));
	el.selectObjectButton.setAttribute("data-pressed", String(canvasEditor.enabled && !tool));
	if (isTable) return;
	const styleDisabled = disabled || (selected ? !path || !canEditObject(path, "paint") : !pageCan("insert"));
	el.shapeFill.disabled = el.shapeStroke.disabled = styleDisabled || line;
	el.shapeFillColor.disabled = styleDisabled || line;
	el.shapeStrokeColor.disabled = styleDisabled;
	el.shapeWidth.disabled = styleDisabled || !line && !shapePaintPressed(el.shapeStroke) && !shapePaintMixed(el.shapeStroke);
}

const LIGHT_EDIT_OPERATIONS = new Set([
	"ofdgoTransformObject", "ofdgoTransformObjects", "ofdgoTransformMatrix", "ofdgoRotateObjects", "ofdgoFlipObjects", "ofdgoResizeObjects",
	"ofdgoAlignObject", "ofdgoAlignObjects", "ofdgoDistributeObjects", "ofdgoStyleObjects", "ofdgoUpdatePathStyle", "ofdgoCompositeTextColor",
	"ofdgoUpdateText", "ofdgoStyleText", "ofdgoFormatText", "ofdgoStyleTextFonts", "ofdgoLayoutText", "ofdgoLayoutTexts",
	"ofdgoSaveRichText", "ofdgoCommitParagraph", "ofdgoUpdateTextSelection", "ofdgoReplaceTextMatch", "ofdgoCropImage", "ofdgoResetImageCrop", "ofdgoResetCompositeCrop",
	"ofdgoFitImage", "ofdgoReshapeObject", "ofdgoReshapeLine", "ofdgoEraseObjects", "ofdgoEraseObjectsPath", "ofdgoPasteStyle",
	"ofdgoDeleteObject", "ofdgoDeleteObjects", "ofdgoCopyObjects", "ofdgoPasteObjects", "ofdgoOrderObjects", "ofdgoGroupObjects",
	"ofdgoInsertShape", "ofdgoInsertText", "ofdgoInsertInk", "ofdgoInsertTable", "ofdgoTableAction", "ofdgoTableCellRichText", "ofdgoStyleTableCells", "ofdgoFormatTableCells", "ofdgoChangeAnnotations", "ofdgoChangeSelection", "ofdgoChangeCompositeObjects",
	"ofdgoUndo", "ofdgoRedo",
]);

const TOOLBAR_INPUT_OPERATIONS = new Set([
	"ofdgoStyleTextFonts", "ofdgoFormatTableCells", "ofdgoFormatText", "ofdgoStyleText",
	"ofdgoUpdateText", "ofdgoLayoutTexts", "ofdgoLayoutText", "ofdgoUpdatePathStyle", "ofdgoStyleTableCells",
]);

function flushPendingFontTasks(tab) {
	if (!tab || tab.closed || !isForegroundDocument(tab)) return;
	const target = tab.state;
	if (target.fontSyncPending) window.setTimeout(syncUserFonts, 0);
	if (target.fontRenderPending) window.setTimeout(refreshPendingFonts, 0);
	if (tab.pendingAutoFonts) window.setTimeout(() => runPendingAutoFonts(tab), 0);
}

async function changeDocument(name, item, ...args) {
	const tab = documentTab(), state = tab.state;
	const callWASM = (name, ...args) => callTabWASM(tab, name, ...args);
	if (!state.editing || document.body.hasAttribute("data-busy")) {
		return;
	}
	if (tab.lightEditTask || tab.lightEditQueue) {
		const queuedWasmSeq = state.wasmSeq, queuedSessionSeq = state.sessionSeq, queuedRevision = state.editorInfo?.revision;
		const queuedMembers = item && typeof item.index === "number" && !item.items && Array.isArray(item.id)
			? item.id.map(id => typeof id === "string" ? canvasEditor.pageItem(item.index, id) : null) : null;
		const previous = tab.lightEditQueue || tab.lightEditPromise || Promise.resolve();
		let release;
		const slot = new Promise(resolve => { release = resolve; });
		const tail = previous.catch(() => {}).then(() => slot);
		tab.lightEditQueue = tail;
		try {
			await previous.catch(() => {});
			while (tab.lightEditPromise) await tab.lightEditPromise.catch(() => {});
			if (tab.closed || tab.state !== state || !isForegroundDocument(tab) || !state.editing || state.wasmSeq !== queuedWasmSeq || state.sessionSeq !== queuedSessionSeq || document.body.hasAttribute("data-busy")) {
				return;
			}
			if (name === "ofdgoUndo" && !state.editorInfo?.canUndo || name === "ofdgoRedo" && !state.editorInfo?.canRedo) {
				return;
			}
			if (item && queuedRevision !== state.editorInfo?.revision && typeof item.index === "number" && !item.draft && !item.selectionIDs && !item.paragraphIDs && !["ofdgoUndo", "ofdgoRedo"].includes(name)) {
				const ids = item.items ? item.items.map(member => member.id) : Array.isArray(item.id) ? item.id : [item.id];
				const oldMembers = item.items ? item.items
					: Array.isArray(item.id)
					? (queuedMembers && queuedMembers.length === ids.length && queuedMembers.every(Boolean)
						? queuedMembers
						: ids.map(id => {
							const templateRoot = typeof id === "string" && id.startsWith("template:") && id.indexOf("/") === id.lastIndexOf("/");
							const parent = !templateRoot && typeof id === "string" && id.includes("/") ? id.slice(0, id.lastIndexOf("/")) : "";
							return ids.length === 1 ? item : { scoped: Boolean(parent) || templateRoot, parent };
						}))
					: [item];
				if (pageView.pageShell(item.index)?.classList.contains("rendered") && ids.length && ids.every(id => typeof id === "string")) {
					const resolved = ids.map(id => canvasEditor.pageItem(item.index, id));
					if (resolved.some(entry => !entry)) return;
					const topologyChanged = oldMembers.length !== resolved.length || oldMembers.some((oldMember, idx) =>
						Boolean(oldMember.scoped) !== Boolean(resolved[idx].scoped)
						|| (oldMember.parent || "") !== (resolved[idx].parent || ""));
					if (topologyChanged) return;
					if (item.items) {
						item = { ...selectionBounds(resolved), items: resolved, id: resolved.map(entry => entry.id),
							index: item.index, page: resolved[0].page, surface: resolved[0].surface };
					} else if (Array.isArray(item.id)) {
						item = { ...resolved[0], id: ids, items: resolved.length > 1 ? resolved : undefined };
					} else {
						item = resolved[0];
					}
				}
			}
			return await runChangeDocument(tab, state, callWASM, name, item, args);
		} finally {
			release();
			if (tab.lightEditQueue === tail) {
				tab.lightEditQueue = null;
				if (!tab.lightEditTask && !tab.busy && isForegroundDocument(tab)) flushPendingFontTasks(tab);
			}
		}
	}
	return await runChangeDocument(tab, state, callWASM, name, item, args);
}

async function runChangeDocument(tab, state, callWASM, name, item, args) {
	if (!state.editing || document.body.hasAttribute("data-busy") || tab.lightEditTask) {
		return;
	}
	let openSeq = state.openSeq;
	const active = document.activeElement;
	const focusCanvas = !TOOLBAR_INPUT_OPERATIONS.has(name);
	const toolbarFocus = !focusCanvas && el.editorTools.contains(active) && active.matches('input:not([type="color"]), textarea') ? active : null;
	const previous = pageView.currentPageInfo() || state.doc.pages[Math.min(state.pageIndex, state.doc.pages.length - 1)] || {};
	const originalDocument = state.doc;
	const before = editorLocation(), revision = state.editorInfo.revision, wasmSeq = state.wasmSeq;
	const restoring = name === "ofdgoUndo" || name === "ofdgoRedo";
	const { scrollLeft, scrollTop } = el.viewerPanel;
	const importing = name === "ofdgoImportPages" || name === "ofdgoImportImages" || name === "ofdgoImportDocuments";
	const changingFont = name === "ofdgoChangeFontBinding" || name === "ofdgoProcessFonts";
	const lightEdit = LIGHT_EDIT_OPERATIONS.has(name) && !importing && !changingFont;
	let refreshManagement = false;
	state.imageImporting = name === "ofdgoImportImages";
	if (importing) state.importing = true;
	if (name === "ofdgoProcessFonts") state.fontProcessResult = null;
	let lightBusyTimer = null;
	let finishLightEdit = null;
	if (lightEdit) {
		tab.lightEditTask = true;
		tab.lightEditPromise = new Promise(resolve => { finishLightEdit = resolve; });
		lightBusyTimer = window.setTimeout(() => {
			if (tab.lightEditTask && isForegroundDocument(tab) && openSeq === state.openSeq) {
				tab.editTask = true;
				setBusy(true, "", null, "", tab);
			}
		}, 180);
	} else {
		tab.editTask = true;
		setBusy(true, importing ? name === "ofdgoImportDocuments" ? "正在导入文档" : "正在导入页面" : name === "ofdgoProcessFonts" ? args[0] === 2 ? "正在外置字体" : "正在嵌入字体" : "", null);
	}
	const progressTimer = name === "ofdgoChangeFontBinding" ? window.setTimeout(() => {
		if (isForegroundDocument(tab) && openSeq === state.openSeq && document.body.hasAttribute("data-busy")) {
			el.progressPanel.hidden = false;
			setProgress("正在处理字体", null);
		}
	}, 250) : null;
	try {
		args = await Promise.all(args.map(value => typeof value === "function" ? value() : value));
		if (tab.closed || state.wasmSeq !== wasmSeq || state.doc !== originalDocument || state.editorInfo?.revision !== revision) {
			return;
		}
		const scope = objectParent(item);
		const operation = { ofdgoTransformObject: "transform", ofdgoTransformObjects: "transform", ofdgoTransformMatrix: "matrix", ofdgoRotateObjects: "rotate", ofdgoFlipObjects: "flip", ofdgoResizeObjects: "resize",
			ofdgoAlignObject: "align", ofdgoAlignObjects: "align", ofdgoDistributeObjects: "distribute", ofdgoStyleObjects: "style", ofdgoUpdatePathStyle: "paint", ofdgoCompositeTextColor: "textColor",
			ofdgoUpdateText: "text", ofdgoStyleText: "textStyle", ofdgoFormatText: "formatText", ofdgoCropImage: "crop", ofdgoLayoutText: "layout", ofdgoFitImage: "fit", ofdgoResetCompositeCrop: "resetCrop",
			ofdgoReshapeObject: "reshape", ofdgoReshapeLine: "line", ofdgoEraseObjects: "erase", ofdgoEraseObjectsPath: "erasePath", ofdgoPasteStyle: "pasteStyle",
			ofdgoDeleteObject: "delete", ofdgoDeleteObjects: "delete", ofdgoCopyObjects: "copy", ofdgoOrderObjects: "order", ofdgoGroupObjects: "group" }[name];
		const members = item?.items ? [...item.items].sort((a, b) => a.order - b.order) : item ? [item] : [];
		const scoped = members.some(member => member.scoped);
		const ids = item ? Array.isArray(item.id) && !item.items ? item.id : members.map(member => member.id) : [];
		const annotated = !scoped && ids.some(id => typeof id === "string" && (id.startsWith("annotation:") || id.startsWith("signature:")));
		const inserting = ["ofdgoInsertShape", "ofdgoInsertText", "ofdgoInsertImage", "ofdgoInsertInk", "ofdgoInsertTable"].includes(name) || name === "ofdgoSaveRichText" && !item;
		const editingAnnotation = name === "ofdgoWriteAnnotation" && Boolean(state.annotationCreate?.item);
		const scopedRichText = scoped && name === "ofdgoSaveRichText";
		if (scopedRichText) args.push(scope);
		const textSelection = name === "ofdgoUpdateTextSelection";
		const commitParagraph = name === "ofdgoCommitParagraph";
		if (scoped && !operation && !textSelection && !commitParagraph && !scopedRichText && !["ofdgoLayoutTexts", "ofdgoStyleTextFonts"].includes(name)) throw new Error("内部对象暂不支持此操作");
		const runChangeCall = () => ["ofdgoStyleText", "ofdgoFormatText", "ofdgoLayoutTexts", "ofdgoStyleTextFonts"].includes(name)
			? callWASM(name, item.index, ids, ...args)
			: commitParagraph
			? callWASM(name, item.index, item.paragraphIDs, ...args)
			: textSelection
			? callWASM(name, item.index, item.selectionIDs, ...args)
			: scoped && operation && (scope === null || operation === "copy" && members.some(member => member.container !== members[0].container))
			? callWASM("ofdgoChangeSelection", item.index, ids, operation, ...args)
			: scoped && !scopedRichText
			? callWASM("ofdgoChangeCompositeObjects", item.index, scope, ids, operation, ...args)
			: annotated && operation ? callWASM("ofdgoChangeSelection", item.index, ids, operation, ...args)
			: callWASM(name, ...(item ? [item.index, item.id] : []), ...args);
		let doc;
		if (name === "ofdgoReplaceTextMatch" || name === "ofdgoReplaceText") {
			const recoveredFonts = [], attempted = new Set();
			const replacementText = name === "ofdgoReplaceTextMatch" ? args[3] : args[2];
			const searchOpts = name === "ofdgoReplaceTextMatch" ? args[4] : args[3];
			const fontArgIndex = name === "ofdgoReplaceTextMatch" ? 5 : 4;
			const targetItem = name === "ofdgoReplaceTextMatch" ? { index: args[0] } : null;
			while (true) {
				try {
					doc = await runChangeCall();
					break;
				} catch (error) {
					const fontID = error.missingGlyphs?.fontID;
					if (!fontID || attempted.has(fontID)) throw error;
					attempted.add(fontID);
					const missingChars = error.missingGlyphs.characters || "";
					const checkText = searchOpts?.regex ? missingChars : [...new Set([...String(replacementText || ""), ...missingChars])].join("");
					const recovered = await recoverEmbeddedFont(tab, fontID, checkText, targetItem);
					if (!recovered) throw error;
					recoveredFonts.push({ key: fontID, data: recovered.data });
					args[fontArgIndex] = recoveredFonts;
				}
			}
		} else {
			doc = await runChangeCall();
		}
		if (tab.closed || state.doc !== originalDocument || state.editorInfo?.revision !== revision) return;
		if (!isForegroundDocument(tab) || openSeq !== state.openSeq) {
			if (!tab.closed && doc.pages) {
				tab.state.doc = doc;
				tab.state.editorInfo = {revision: doc.revision, canUndo: doc.canUndo, canRedo: doc.canRedo,
					pageCapabilities: doc.pageCapabilities, editWarnings: doc.editWarnings || []};
				tab.state.dirty = state.encryptionDirty || doc.revision !== state.savedRevision;
				clearTabPageCaches(tab.state);
				await refreshDocumentTab(tab);
				return true;
			}
			return;
		}
		if (name === "ofdgoChangeInvoice") invoicePanel.result = doc.invoiceResult;
		if (name === "ofdgoProcessFonts") state.fontProcessResult = doc.fontChanges || [];
		if (name === "ofdgoReplaceText") state.lastReplaceResult = doc.replaceResult || null;
		if (name === "ofdgoRedactRegions" || name === "ofdgoRedactSearch") state.lastRedactReport = doc.report || null;
		const isRichTextCommit = name === "ofdgoSaveRichText" || name === "ofdgoCommitParagraph" || name === "ofdgoTableCellRichText";
		if (doc.changes?.fontsChanged || changingFont || restoring) state.recoveredFonts?.clear();
		if (doc.revision === state.editorInfo?.revision && !(isRichTextCommit && canvasEditor.input?.refreshPending)) {
			if (doc.changes?.fontsChanged && isForegroundDocument(tab) && openSeq === state.openSeq) {
				if (doc.fonts) state.doc.fonts = doc.fonts;
				state.fontDirty = true;
				renderDocumentFonts();
				updatePendingChanges();
				if (name === "ofdgoStyleTextFonts") setStatus("已补全内嵌字体，保存时将重新裁剪");
			}
			return true;
		}
		const richEditing = isRichTextCommit && canvasEditor.input?.rich && canvasEditor.input;
		if (richEditing?.saving) {
			richEditing.rich.markSaved();
			richEditing.refreshPending = true;
		}
		if (richEditing?.saving && (richEditing.item.draft || richEditing.item.paragraphIDs) && doc.selectedIDs?.length) {
			richEditing.item.id = doc.selectedIDs[0];
			richEditing.item.draft = false;
			delete richEditing.item.paragraphIDs;
			delete richEditing.item.selectionIDs;
		}
		const restoredView = name === "ofdgoUndo" ? state.editorViews.get(revision) : name === "ofdgoRedo" ? state.editorViews.get(doc.revision) : null;
		if (restoredView?.reading && state.savedRevision === revision) state.savedRevision = doc.revision;
		refreshManagement = el.documentPanel.open && (name === "ofdgoChangeDocument" || name === "ofdgoImportDocuments" || name === "ofdgoUpdateInfo" || restoring);
		const previousDocument = state.doc.documents?.[state.doc.documentIndex || 0];
		const nextDocument = doc.documents?.[doc.documentIndex || 0];
		const sameDocument = previousDocument?.id && previousDocument.id === nextDocument?.id && state.doc.documentIndex === doc.documentIndex;
		const documentChanged = (state.doc.documentVersion || "") !== (doc.documentVersion || "")
			|| previousDocument?.id !== nextDocument?.id || previousDocument?.root !== nextDocument?.root
			&& !(sameDocument && (changingFont || restoring));
		const packageChanged = documentChanged || name === "ofdgoChangeDocument" || name === "ofdgoImportDocuments" || restoring
			&& JSON.stringify(doc.documents?.map(entry => [entry.root, entry.id])) !== JSON.stringify(state.doc.documents?.map(entry => [entry.root, entry.id]));
		if (packageChanged) {
			if (state.documentManagement && (name === "ofdgoImportDocuments" || name === "ofdgoChangeDocument" && args[0] === "add")) {
				state.documentManagement.key = documentEntryKey(nextDocument);
			}
			state.objectClipboardToken = state.styleClipboard = null;
			state.pageSelection.clear();
			state.pageSelectionAnchor = null;
			state.pageMultiSelect = false;
			state.outlineSelection = null;
			state.outlineExpanded.clear();
			canvasEditor.clear();
			canvasEditor.clearPages();
			canvasEditor.setTool("");
			if (!state.editing) {
				state.recoveredFonts?.clear();
				state.recoveringFonts?.clear();
			}
			if (documentChanged) {
				delete state.textDefaults.fontChoice;
				updateTextFonts(null, true);
			}
			state.ofdBytes = null;
			setEditorInfo(doc);
			openSeq = advanceDocumentSequence();
			await openDocument({ doc, openSeq, keepLocalFonts: documentChanged, skipAutoFonts: !documentChanged, resetScroll: documentChanged, clearSelection: true,
				pageIndex: documentChanged ? 0 : state.pageIndex, fitMode: state.fitMode, scale: state.scale });
			if (openSeq === state.openSeq) {
				if (isForegroundDocument(tab)) {
					if (!restoring) rememberEditorView(before, revision);
				} else if (!tab.closed) await refreshDocumentTab(tab);
				return true;
			}
			return;
		}
		const view = restoredView;
		const location = name === "ofdgoUndo" ? view?.before : view?.after;
		const restoredIndex = location ? pageIndexByID(doc.pages, location.page) : -1;
		if (restoring && JSON.stringify(doc.outlines) !== JSON.stringify(state.doc.outlines)) {
			state.outlineSelection = null;
			state.outlineExpanded.clear();
		}
		setEditorInfo(doc);
		if (name === "ofdgoUpdateInfo") {
			for (const key of [...INFO_FIELDS, "keywords", "customData", "documents", "documentIndex"]) state.doc[key] = doc[key];
			renderMeta();
			updateControls();
			rememberEditorView(before, revision);
			return true;
		}
		if (name === "ofdgoChangeOutline" || name === "ofdgoMoveOutline") {
			remapOutlineExpansion(name, args, doc.outlinePath);
			state.doc.outlines = doc.outlines;
			state.outlineSelection = doc.outlinePath;
			renderOutlines(false);
			showNavigation(el.outlinesTab);
			updateControls();
			rememberEditorView(before, revision);
			return true;
		}
		const clearSelection = !item && !editingAnnotation || name === "ofdgoChangeAnnotations" && args[0] === "delete"
			|| ["ofdgoDeleteObject", "ofdgoDeleteObjects", "ofdgoEraseObjects", "ofdgoEraseObjectsPath"].includes(name);
		let nextSelection = null;
		if (name === "ofdgoCopyObjects" || ["ofdgoPasteObjects", "ofdgoImportObjects"].includes(name) || name === "ofdgoGroupObjects" || inserting || name === "ofdgoWriteAnnotation" && !editingAnnotation) {
			state.selectObjects = true;
			if (name !== "ofdgoInsertInk") canvasEditor.setTool("");
			pageView.setPan(false);
			nextSelection = { index: item?.index ?? args[0], ids: name === "ofdgoInsertInk" ? [] : doc.selectedIDs };
			canvasEditor.pendingSelection = nextSelection;
		}
		if (scoped && name === "ofdgoOrderObjects") {
			nextSelection = { index: item.index, ids: doc.selectedIDs };
			canvasEditor.pendingSelection = nextSelection;
		}
		if (textSelection || commitParagraph) {
			nextSelection = { index: item.index, ids: doc.selectedIDs || [] };
			canvasEditor.pendingSelection = nextSelection;
		}
		const changedPages = !doc.changes?.all && Array.isArray(doc.changes?.pages) ? doc.changes.pages : null;
		const singleChangedPage = changedPages?.length === 1 ? changedPages[0] : -1;
		const visibleCurrentPage = idx => idx === state.pageIndex || state.pageLayout > 1 && pageView.pairPageIndex(state.pageIndex) === idx;
		const singlePageUndo = restoring && singleChangedPage >= 0 && visibleCurrentPage(singleChangedPage) && (restoredIndex < 0 || restoredIndex === singleChangedPage);
		const singlePageWriteAnnotation = name === "ofdgoWriteAnnotation" && singleChangedPage >= 0 && Boolean(pageView.pageShell(singleChangedPage));
		const singlePageRedact = name === "ofdgoRedactRegions" && singleChangedPage >= 0 && Boolean(pageView.pageShell(singleChangedPage));
		const candidateSinglePage = !changingFont && (singlePageUndo || Boolean(item) || ["ofdgoPasteObjects", "ofdgoImportObjects", "ofdgoReplaceTextMatch"].includes(name) || inserting || editingAnnotation || singlePageWriteAnnotation || singlePageRedact);
		const targetPageIndex = singlePageUndo || singlePageWriteAnnotation || singlePageRedact ? singleChangedPage : item ? item.index : args[0];
		const oldTargetPage = state.doc.pages?.[targetPageIndex];
		const newTargetPage = doc.pages?.[targetPageIndex];
		const sameTargetPageSize = Boolean(oldTargetPage && newTargetPage
			&& oldTargetPage.id === newTargetPage.id && oldTargetPage.width === newTargetPage.width && oldTargetPage.height === newTargetPage.height);
		const multiPageAllChanged = Boolean(doc.changes?.all) && doc.pageCount > 1;
		const singlePageEdit = candidateSinglePage && sameTargetPageSize && !multiPageAllChanged;
		const inPlacePage = singlePageEdit && !doc.resynchronized;
		const partialUndo = restoring && !doc.resynchronized && !changingFont && Boolean(changedPages?.length) && samePagesGeometry(state.doc, doc);
		if (singlePageUndo && location) canvasEditor.pendingSelection = { index: singleChangedPage, ids: location.ids };
		if (inPlacePage) {
			await refreshEditorPage(doc, targetPageIndex, openSeq, clearSelection, { inPlace: true });
		} else if (partialUndo) {
			const samePage = pageIndexByID(doc.pages, previous.id);
			const pageIndex = restoredIndex >= 0 ? restoredIndex : doc.pageIndex ?? (samePage < 0 ? Math.min(state.pageIndex, doc.pageCount - 1) : samePage);
			await refreshChangedPages(doc, changedPages, pageIndex, openSeq, clearSelection, restoredIndex >= 0 ? { index: restoredIndex, ids: location.ids } : nextSelection);
		} else {
			openSeq = advanceDocumentSequence(true);
			if (changingFont) {
				await refreshFontBinding(doc, openSeq);
			} else if (singlePageEdit) {
				await refreshEditorPage(doc, targetPageIndex, openSeq, clearSelection);
			} else {
				const samePage = pageIndexByID(doc.pages, previous.id);
				const pageIndex = restoredIndex >= 0 ? restoredIndex : doc.pageIndex ?? (samePage < 0 ? Math.min(state.pageIndex, doc.pageCount - 1) : samePage);
				const page = doc.pages[pageIndex];
				const keepScroll = doc.pageIndex === undefined && page.id === previous.id && pageIndex === state.pageIndex
					&& page.width === previous.width && page.height === previous.height;
				const keepSearch = name === "ofdgoReplaceText" || name === "ofdgoRedactSearch" || restoring;
				const fallbackSelection = !clearSelection && item && typeof item.index === "number" && ids.length ? { index: item.index, ids } : null;
				await openDocument({ doc, openSeq, skipAutoFonts: true, pageIndex, fitMode: state.fitMode, scale: state.scale,
					keepPreview: true, keepSearch, clearSelection, selection: restoredIndex >= 0 ? { index: restoredIndex, ids: location.ids } : (nextSelection || fallbackSelection),
					previewScroll: keepScroll ? { scrollLeft, scrollTop } : null });
			}
		}
		if (openSeq === state.openSeq) {
			if (isForegroundDocument(tab)) {
				if (!restoring) rememberEditorView(before, revision);
				if (el.annotationsTab.getAttribute("data-selected") === "true") await loadAnnotationSummary();
				if (!toolbarFocus && !changingFont && !canvasEditor.input && !formDialogOpen() && isForegroundDocument(tab)) canvasEditor.focus();
			} else if (!tab.closed) await refreshDocumentTab(tab);
			return true;
		}
	} catch (err) {
		refreshManagement = false;
		if (changingFont) err.message = fontBindingError(err.message);
		if (name === "ofdgoChangeInvoice") err.message = invoiceIssues([err.message]);
		if (isForegroundDocument(tab) && openSeq === state.openSeq) {
			if ((name === "ofdgoSaveRichText" || name === "ofdgoCommitParagraph" || name === "ofdgoTableCellRichText" || name === "ofdgoUpdateText" || name === "ofdgoUpdateTextSelection") && canvasEditor.input?.saving) {
				canvasEditor.setTextError(err);
			} else if (settingsElements.Panel.open) {
				settingsElements.Status.textContent = err.message;
			} else if (fontBindingElements.Panel.open) {
				fontBindingElements.Status.textContent = fontBindingError(err.message);
			} else if (el.annotationCreate.open) {
				el.annotationCreateStatus.textContent = err.message;
			} else if (el.annotationNote.open) {
				el.annotationStatus.textContent = err.message;
			} else if (el.batchPagesPanel.open) {
				el.batchPagesStatus.textContent = err.message;
			} else if (el.objectStylePanel.open) {
				el.objectStyleStatus.textContent = err.message;
			} else if (el.objectBoundsPanel.open) {
				el.objectBoundsStatus.textContent = err.message;
			} else if (el.outlinePanel.open) {
				el.outlineStatus.textContent = err.message;
			} else if (el.structureDialog.open) {
				el.structureStatus.textContent = err.message;
			} else if (el.infoPanel.open) {
				el.infoStatus.textContent = err.message;
			} else if (el.attachmentDialog.open) {
				el.attachmentStatus.textContent = err.message;
			} else if (el.pagePanel.open) {
				el.pageStatus.textContent = err.message;
			} else if (el.paragraphPanel.open) {
				el.paragraphStatus.textContent = err.message;
			} else if (el.tablePanel.open) {
				el.tableStatus.textContent = err.message;
			} else if (el.tableBorderPanel.open) {
				el.tableBorderStatus.textContent = err.message;
			} else if (el.createPanel.open) {
				el.createStatus.textContent = err.message;
			} else if (el.importPanel.open) {
				el.importStatus.textContent = err.message;
			} else if (el.versionPanel.open) {
				el.versionStatus.textContent = err.message;
			} else if (el.documentPanel.open) {
				el.documentStatus.textContent = err.message;
			} else if (el.redactPanel.open) {
				el.redactStatus.textContent = err.message;
			} else if (el.stampLibraryPanel.open) {
				el.stampLibraryStatus.textContent = err.message;
			} else if (resourceElements.Panel.open) {
				resourceElements.Status.textContent = resourceError(err.message);
			} else {
				showError(err, false);
			}
		}
	} finally {
		if (progressTimer !== null) window.clearTimeout(progressTimer);
		if (lightBusyTimer !== null) window.clearTimeout(lightBusyTimer);
		const hadBusy = tab.editTask;
		tab.lightEditTask = false;
		tab.editTask = false;
		if (importing) {
			state.importing = false;
			state.imageImporting = false;
			state.exportRequestID = 0;
			if (isForegroundDocument(tab)) {
				el.createCancel.disabled = false;
				el.cancelExportButton.hidden = true;
				el.importCancel.disabled = false;
			}
		}
		if (hadBusy || !lightEdit) {
			setBusy(false, "", 0, "", tab);
		} else if (!tab.lightEditQueue) {
			flushPendingFontTasks(tab);
		}
		if (finishLightEdit) {
			tab.lightEditPromise = null;
			finishLightEdit();
		}
		if (isForegroundDocument(tab) && openSeq === state.openSeq) {
			if (refreshManagement) await refreshDocumentManagement();
			if (toolbarFocus?.isConnected && !toolbarFocus.disabled && !canvasEditor.input && !formDialogOpen()) toolbarFocus.focus({ preventScroll: true });
		}
	}
}

async function refreshFontBinding(doc, openSeq) {
	const indices = new Set([state.pageIndex, ...state.visiblePages, ...state.visibleThumbnails]);
	for (const shell of el.svgHost.querySelectorAll(".page-shell.rendered")) indices.add(Number(shell.dataset.pageIndex));
	state.doc = doc;
	resetSearch();
	state.documentSelection = null;
	pageView.resetPageLoading();
	clearTabPageCaches(state, { releaseResources: false });
	canvasEditor.clear();
	try {
		try {
			const details = await callWASM("ofdgoDocumentInfo");
			if (openSeq !== state.openSeq) return;
			Object.assign(doc, details, { detailsPending: false, detailsError: "" });
		} catch (err) {
			if (openSeq !== state.openSeq) return;
			Object.assign(doc, { detailsPending: false, detailsError: err.message });
		}
		for (const index of indices) {
			try {
				const page = await pageView.loadPageData(index, { openSeq, priority: 0, refresh: true });
				if (openSeq !== state.openSeq) return;
				if (page) {
					pageView.mountPageSVG(index, page, openSeq);
					pageView.updateThumbnail(index, openSeq);
				}
			} catch (err) {
				if (openSeq !== state.openSeq) return;
				pageView.unmountPage(index);
				pageView.markFlowPageError(index, err);
				pageView.markThumbnailError(index);
				showError(err, false);
			}
		}
	} finally {
		if (openSeq === state.openSeq) {
			pageView.releasePageResources();
			renderMeta(true);
			updateControls();
			loadDocumentDetails(openSeq);
			for (const shell of el.svgHost.children) pageView.observeFlowPage(shell);
			for (const button of el.pageList.children) pageView.observeThumbnail(button, Number(button.dataset.pageIndex), openSeq);
		}
	}
}

async function refreshEditorPage(doc, index, openSeq, clearSelection = false, options = {}) {
	if (doc.resynchronized) {
		await openDocument({doc, openSeq, skipAutoFonts:true, pageIndex:state.pageIndex, fitMode:state.fitMode, scale:state.scale, keepPreview:true, clearSelection, resetEditor:false});
		return;
	}
	const inPlace = Boolean(options.inPlace);
	state.doc = doc;
	const retained = doc.detailsUnchanged && !doc.detailsPending && !doc.detailsError;
	const search = state.searchQuery ? refreshSearchPages([index], openSeq) : null;
	if (search) {
		state.searchRefreshPromise = search;
		search.finally(() => { if (state.searchRefreshPromise === search) state.searchRefreshPromise = null; });
	}
	state.documentSelection = null;
	if (inPlace) pageView.cancelPageTasks(index);
	else pageView.resetPageLoading();
	let details;
	try {
		const [page, prepared] = await Promise.all([
			pageView.loadPageData(index, { openSeq, priority: 0, refresh: true }),
			retained ? doc : callWASM("ofdgoDocumentInfo").catch(err => ({ detailsError: err.message })),
		]);
		if (openSeq !== state.openSeq) {
			return;
		}
		details = prepared.detailsError ? null : prepared;
		Object.assign(doc, { detailsPending: false, detailsError: "" }, prepared);
		if (clearSelection) {
			const pending = canvasEditor.pendingSelection;
			canvasEditor.clearSelection();
			canvasEditor.pendingSelection = pending;
		}
		pageView.mountPageSVG(index, page, openSeq, null, { patch: inPlace });
		if (inPlace) pageView.scheduleThumbnailRefresh(index, openSeq);
		else pageView.updateThumbnail(index, openSeq);
		setStatus(pageStatus(state.pageIndex, doc.pageCount));
	} catch (err) {
		if (openSeq === state.openSeq) {
			if (canvasEditor.input?.saving && canvasEditor.input.rich && canvasEditor.input.item.index === index) {
				canvasEditor.select(canvasEditor.input.item);
			} else {
				state.pageCache.delete(index);
				state.thumbCache.delete(index);
				state.detachedPages.delete(index);
				canvasEditor.detachPage(index);
				canvasEditor.clear();
				const shell = pageView.pageShell(index);
				if (shell) {
					const surface = shell._surface || shell.querySelector(":scope > .page-surface");
					if (surface) {
						clearSurfaceOverlays(surface, false);
						surface.replaceChildren();
						surface._page = null;
					}
					shell.classList.remove("rendered");
				}
				pageView.markFlowPageError(index, err);
				pageView.markThumbnailError(index);
			}
		}
		throw err;
	} finally {
		if (openSeq === state.openSeq) {
			pageView.releasePageResources();
			if (!inPlace || !retained) renderMeta(true);
			updateControls({ light: inPlace && retained });
			if (!inPlace || !retained) loadDocumentDetails(openSeq, details);
			if (search && !inPlace) await search;
			if (!inPlace) {
				for (const shell of el.svgHost.children) pageView.observeFlowPage(shell);
				for (const button of el.pageList.children) pageView.observeThumbnail(button, Number(button.dataset.pageIndex), openSeq);
			}
		}
	}
}

function samePagesGeometry(oldDoc, newDoc) {
	if (!oldDoc || !newDoc) return false;
	const count = oldDoc.pageCount || 0;
	if (count !== (newDoc.pageCount || 0) || count < 1) return false;
	const oldSparse = sparsePagesMeta.get(oldDoc.pages), newSparse = sparsePagesMeta.get(newDoc.pages);
	if (oldSparse && newSparse) {
		const od = oldDoc.defaultPageSize, nd = newDoc.defaultPageSize;
		if (od?.width !== nd?.width || od?.height !== nd?.height) return false;
		if (oldSparse.pageIds !== newSparse.pageIds) {
			const op = oldSparse.pageIds, np = newSparse.pageIds;
			for (let i = 0; i < count; i++) {
				const oid = oldSparse.overrides.get(i)?.id ?? (op && i < op.length ? op[i] : String(i + 1));
				const nid = newSparse.overrides.get(i)?.id ?? (np && i < np.length ? np[i] : String(i + 1));
				if (oid !== nid) return false;
			}
		}
		const keys = new Set([...oldSparse.overrides.keys(), ...newSparse.overrides.keys()]);
		for (const i of keys) {
			const a = oldDoc.pages[i], b = newDoc.pages[i];
			if (!a || !b || a.id !== b.id || a.width !== b.width || a.height !== b.height) return false;
		}
		return true;
	}
	for (let i = 0; i < count; i++) {
		const a = oldDoc.pages[i], b = newDoc.pages[i];
		if (!a || !b || a.id !== b.id || a.width !== b.width || a.height !== b.height) return false;
	}
	return true;
}

async function refreshChangedPages(doc, changedPages, targetPageIndex, openSeq, clearSelection = false, selection = null) {
	const previousDoc = state.doc;
	const outlinesChanged = JSON.stringify(doc.outlines) !== JSON.stringify(previousDoc?.outlines);
	const retained = doc.detailsUnchanged && !doc.detailsPending && !doc.detailsError;
	state.doc = doc;
	if (outlinesChanged) renderOutlines(false);
	const changedSet = new Set(changedPages.filter(idx => Number.isInteger(idx) && idx >= 0 && idx < doc.pageCount));
	const search = state.searchQuery && changedSet.size ? refreshSearchPages([...changedSet], openSeq) : null;
	if (search) {
		state.searchRefreshPromise = search;
		search.finally(() => { if (state.searchRefreshPromise === search) state.searchRefreshPromise = null; });
	}
	state.documentSelection = null;
	if (clearSelection) canvasEditor.clearSelection();
	if (selection) canvasEditor.pendingSelection = selection;
	for (const idx of changedSet) {
		pageView.cancelPageTasks(idx);
		state.pageCache.delete(idx);
		state.thumbCache.delete(idx);
		state.detachedPages.delete(idx);
		canvasEditor.detachPage(idx);
		const shell = pageView.pageShell(idx);
		if (shell) {
			const surface = shell.querySelector(".page-surface");
			if (surface) {
				releaseMediaPlayers(surface);
				clearSurfaceOverlays(surface, false);
				surface.replaceChildren();
				surface._page = null;
				delete surface.dataset.textHash;
				delete surface.dataset.annotationsHash;
				delete surface.dataset.linksHash;
			}
			delete shell.dataset.textPending;
			shell.classList.remove("rendered");
		}
	}
	let details;
	try {
		const [, prepared] = await Promise.all([
			pageView.renderPage(targetPageIndex, { openSeq, keepBusy: true, waitPair: true }),
			retained ? doc : callWASM("ofdgoDocumentInfo").catch(err => ({ detailsError: err.message })),
		]);
		if (openSeq !== state.openSeq) return;
		details = prepared.detailsError ? null : prepared;
		Object.assign(doc, { detailsPending: false, detailsError: "" }, prepared);
		for (const idx of changedSet) {
			if (idx === targetPageIndex) continue;
			const shell = pageView.pageShell(idx);
			if (shell && !shell.classList.contains("rendered") && (state.visiblePages.has(idx) || shell.style.visibility !== "hidden")) {
				pageView.renderFlowPage(idx, { openSeq, priority: 1, refresh: true });
			}
		}
		for (const idx of changedSet) pageView.scheduleThumbnailRefresh(idx, openSeq);
		setStatus(pageStatus(state.pageIndex, doc.pageCount));
	} finally {
		if (openSeq === state.openSeq) {
			pageView.releasePageResources();
			if (!retained) renderMeta(true);
			updateControls();
			if (!retained) loadDocumentDetails(openSeq, details);
		}
	}
}

async function openOFDFile() {
	if (workspace.closing) return;
	if (fontManager.canReadLocal() && (nativeHost || fontManager.permission === "granted") && !fontManager.catalogLoaded) {
		fontManager.queryLocal().catch(() => {});
	}
	if (!nativeHost && window.showOpenFilePicker) {
		try {
			const handles = await window.showOpenFilePicker({multiple: true, types: [{description: "OFD、PDF、XPS", accept: {"application/ofd": [".ofd"], "application/pdf": [".pdf"], "application/vnd.ms-xpsdocument": [".xps"], "application/oxps": [".oxps"]}}]});
			if (fontManager.canReadLocal() && fontManager.permission === "granted" && !fontManager.catalogLoaded) {
				fontManager.queryLocal().catch(() => {});
			}
			const files = await Promise.all(handles.map(handle => handle.getFile()));
			for (let index = 0; index < files.length; index++) {
				if (workspace.closing) break;
				await openOFD(files[index], null, handles[index]);
			}
		} catch (error) { if (error.name !== "AbortError") showError(error, !state.doc); }
		return;
	}
	el.ofdInput.value = "";
	el.ofdInput.click();
}

async function openOFDFromViewer() {
	if (state.doc || document.body.hasAttribute("data-busy")) {
		return;
	}
	await openOFDFile();
}

async function openOFDFromDrop(event) {
	if (!event.dataTransfer.types.includes("Files")) {
		return;
	}
	event.preventDefault();
	if (nativeHost) return;
	if (workspace.closing || document.body.hasAttribute("data-busy") || formDialogOpen() || documentDialogs.applicationOpen()) return;
	const files = Array.from(event.dataTransfer.files);
	const handles = Array.from(event.dataTransfer.items).map(item => item.getAsFileSystemHandle?.().catch(() => null));
	if (files.some(isDocumentFile) && fontManager.canReadLocal() && !fontManager.catalogLoaded && (nativeHost || fontManager.permission === "granted")) {
		fontManager.queryLocal().catch(() => {});
	}
	const resolvedHandles = await Promise.all(handles);
	for (let index = 0; index < files.length; index++) {
		if (workspace.closing) break;
		await openOFD(files[index], null, resolvedHandles[index]);
	}
}

function openFontFile(input) {
	if (document.body.hasAttribute("data-busy")) {
		return;
	}
	const editing = canvasEditor.input;
	if (editing) {
		editing.rich?.remember();
		editing.fontDialog = true;
		const finish = () => {
			editing.fontDialog = false;
			input.removeEventListener("change", finish);
			input.removeEventListener("cancel", finish);
			if (canvasEditor.input === editing) editing.input.focus({ preventScroll: true });
		};
		input.addEventListener("change", finish);
		input.addEventListener("cancel", finish);
	}
	input.value = "";
	input.click();
}

function toggleSidebar(side) {
	if (side === "pages") {
		state.showPages = !state.showPages;
		if (COMPACT_LAYOUT.matches) {
			state.showMeta = false;
		}
	} else if (side === "meta") {
		state.showMeta = !state.showMeta;
		if (COMPACT_LAYOUT.matches) {
			state.showPages = false;
		}
	}
	updateSidebarState();
	if (!COMPACT_LAYOUT.matches) {
		resizeViewer();
	}
}

function updateSidebarState() {
	const openingPages = state.showPages && el.pageListPanel.inert;
	const closingPages = !state.showPages && !el.pageListPanel.inert;
	document.body.toggleAttribute("data-hide-pages", !state.showPages);
	document.body.toggleAttribute("data-hide-meta", !state.showMeta);
	el.pageListPanel.inert = !state.showPages;
	el.metaPanel.inert = !state.showMeta;
	el.togglePagesButton.setAttribute("data-pressed", String(state.showPages));
	el.toggleMetaButton.setAttribute("data-pressed", String(state.showMeta));
	if (openingPages) {
		pageView.updatePageListCurrent(true);
	} else if (closingPages) {
		pageView.prunePageRenderQueue();
		pageView.trimPageCache();
	}
}

function syncLayoutMode(event) {
	state.showPages = !event.matches;
	state.showMeta = !event.matches;
	updateSidebarState();
	resizeViewer();
}

let resizeViewerTimer = 0;
let resizeViewerFrame = 0;

function scheduleResizeViewer() {
	pageView.flushScalePreview();
	if (resizeViewerTimer) window.clearTimeout(resizeViewerTimer);
	resizeViewerTimer = window.setTimeout(() => {
		resizeViewerTimer = 0;
		if (resizeViewerFrame) cancelAnimationFrame(resizeViewerFrame);
		resizeViewerFrame = requestAnimationFrame(() => {
			resizeViewerFrame = 0;
			resizeViewer();
		});
	}, 60);
}

function resizeViewer() {
	pageView.flushScalePreview();
	pageView.scrollbarWidth();
	if (state.doc) {
		pageView.invalidateViewportMetrics(state.pageWindow);
		pageView.invalidateViewportMetrics(state.thumbnailWindow);
		pageView.syncThumbnailWindow();
		const anchor = state.fitMode !== "height" ? pageView.scaleAnchor() : null;
		pageView.applyFit(false);
		if (state.fitMode === "height") {
			pageView.scrollToPage(state.pageIndex);
		} else if (anchor) {
			pageView.restoreScaleAnchor(anchor);
		} else if (state.pageWindow) {
			pageView.syncPageWindow(state.pageWindow);
		}
	}
}

function normalizeCompatibilitySettings(raw) {
	const value = raw && typeof raw === "object" ? raw : {};
	const parsed = Number(value.stampOpacity);
	const stampOpacity = !Number.isFinite(parsed) || parsed <= 0 || parsed >= 100 ? 100 : Math.min(100, Math.max(1, Math.round(parsed)));
	return {
		pathCase: value.pathCase === "ignore" ? "ignore" : "strict",
		imageMask: value.imageMask === "relaxed" ? "relaxed" : "strict",
		stampBackground: value.stampBackground === "transparent" ? "transparent" : "keep",
		stampOpacity,
	};
}

function loadCompatibilitySettings() {
	if (nativeHost) return normalizeCompatibilitySettings(null);
	return normalizeCompatibilitySettings(window.ofdgoConfig.read().compatibility);
}

function sameCompatibilitySettings(a, b) {
	return a.pathCase === b.pathCase
		&& a.imageMask === b.imageMask
		&& a.stampBackground === b.stampBackground
		&& a.stampOpacity === b.stampOpacity;
}

function compatibilityPayload(value = compatibilitySettings) {
	return {
		ignorePathCase: value.pathCase === "ignore",
		relaxImageMask: value.imageMask === "relaxed",
		transparentStampBackground: value.stampBackground === "transparent",
		stampOpacity: value.stampOpacity >= 100 ? 0 : value.stampOpacity,
	};
}

function readCompatibilityControls() {
	const root = el.compatibilitySection;
	const rawOpacity = el.compatibilityStampOpacity.value.trim();
	const parsedOpacity = Number(rawOpacity);
	const stampOpacity = rawOpacity === "" ? 100 : Number.isFinite(parsedOpacity) ? Math.min(100, Math.max(1, Math.round(parsedOpacity))) : compatibilitySettings.stampOpacity;
	return normalizeCompatibilitySettings({
		pathCase: root.querySelector('input[name="compatibilityPathCase"]:checked')?.value,
		imageMask: root.querySelector('input[name="compatibilityImageMask"]:checked')?.value,
		stampBackground: root.querySelector('input[name="compatibilityStampBackground"]:checked')?.value,
		stampOpacity,
	});
}

function syncCompatibilityControls() {
	const root = el.compatibilitySection;
	const check = (name, value) => {
		const input = root.querySelector(`input[name="${name}"][value="${value}"]`);
		if (input) input.checked = true;
	};
	check("compatibilityPathCase", compatibilitySettings.pathCase);
	check("compatibilityImageMask", compatibilitySettings.imageMask);
	check("compatibilityStampBackground", compatibilitySettings.stampBackground);
	el.compatibilityStampOpacity.value = String(compatibilitySettings.stampOpacity);
}

function syncActiveCompatibility() {
	compatibilitySyncQueue = compatibilitySyncQueue.then(async () => {
		const tab = documentTab();
		if (!tab || tab.closed) return;
		if (tab.opening || tab.state.saving) {
			tab.compatibilityPending = true;
			return;
		}
		const tabState = tab.state;
		if (tabState.wasmExited) return;
		if (!tabState.ready) {
			tab.compatibilityPending = true;
			return;
		}
		const openSeq = tabState.openSeq;
		const sentCompatibility = compatibilitySettings;
		const result = await callTabWASM(tab, "ofdgoSetCompatibility", compatibilityPayload(sentCompatibility));
		if (tab.closed || openSeq !== tabState.openSeq) return;
		if (sameCompatibilitySettings(compatibilitySettings, sentCompatibility)) tab.compatibilityPending = false;
		if (!tabState.doc) return;
		if (result?.reloaded && result.doc) tabState.doc = normalizeDocument(result.doc);
		if (!isForegroundDocument(tab)) {
			tab.compatibilityPending = true;
			return;
		}
		if (canvasEditor.input || canvasEditor.crop) {
			tabState.fontRenderPending = true;
			return;
		}
		if (tabState.pageWindow) pageView.syncCurrentPageFromScroll();
		await openDocument({
			doc: tabState.doc,
			pageIndex: tabState.pageIndex,
			fitMode: tabState.fitMode,
			scale: tabState.scale,
			skipAutoFonts: true,
			keepPreview: Boolean(tabState.editorInfo),
			previewScroll: { scrollLeft: el.viewerPanel.scrollLeft, scrollTop: el.viewerPanel.scrollTop },
			keepSearch: true,
			restoreTab: true,
		});
		if (tab.print?.context) tab.print.reload(tabState.doc ? { pageCount: tabState.doc.pageCount, permissions: tabState.doc.permissions } : null);
	}).catch(error => reportAppearanceError(error, "compatibility"));
}

function applyCompatibilitySettings(raw, persist = true) {
	const next = normalizeCompatibilitySettings(raw);
	const changed = !sameCompatibilitySettings(compatibilitySettings, next);
	compatibilitySettings = next;
	syncCompatibilityControls();
	if (!changed) return;
	if (persist) {
		if (nativeHost) {
			void nativeHost.call("compatibility", compatibilitySettings).catch(error => reportAppearanceError(error, "compatibility"));
		} else {
			window.ofdgoConfig.write({ compatibility: compatibilitySettings });
		}
	}
	const active = documentTab();
	for (const target of workspace.tabs) if (target !== active) target.compatibilityPending = true;
	syncActiveCompatibility();
}

async function boot() {
	pageView.scrollbarWidth();
	window.ofdgoTheme.connect(nativeHost, error => reportAppearanceError(error, "theme"));
	if (nativeHost) {
		el.printerCategory.hidden = false;
	}
	syncCompatibilityControls();
	el.appearanceButton.addEventListener("click", () => {
		clearAppearanceIdleStatus();
		syncCompatibilityControls();
		documentDialogs.showApplication(el.appearancePanel);
		if (nativeHost) {
			void refreshFileAssociations();
			void refreshVirtualPrinter();
		}
	});
	el.appearanceProgress.addEventListener("click", () => {
		if (window.getSelection()?.toString()) return;
		const category = activeAppearanceCategory();
		const entry = appearanceStatus.get(category);
		if (entry && !entry.busy) setAppearanceStatus("", false, category);
	});
	for (const button of el.appearancePanel.querySelectorAll("[data-appearance-category]")) button.addEventListener("click", () => selectAppearanceCategory(button.dataset.appearanceCategory));
	for (const button of el.appearancePanel.querySelectorAll("[data-theme-choice]")) button.addEventListener("click", () => window.ofdgoTheme.set(button.dataset.themeChoice));
	el.appearancePanel.querySelector('[data-appearance-page="theme"]').addEventListener("click", event => {
		if (event.target.closest("button")) setAppearanceStatus("", false, "theme");
	});
	el.compatibilitySection.addEventListener("change", () => {
		setAppearanceStatus("", false, "compatibility");
		applyCompatibilitySettings(readCompatibilityControls());
	});
	el.printerSection.addEventListener("change", event => handleVirtualPrinterChange(event));
	el.printerSection.querySelector('input[name="printerOutputMode"][value="silent"]').addEventListener("click", () => {
		if (virtualPrinterState?.saveMode === "silent") void pickVirtualPrinterDirectory();
	});
	el.printerLocalButton.addEventListener("click", () => fillVirtualPrinterHost("127.0.0.1"));
	el.printerAllButton.addEventListener("click", () => fillVirtualPrinterHost(""));
	el.printerOutputState.addEventListener("click", () => void pickVirtualPrinterDirectory());
	el.printerInstallButton.addEventListener("click", () => void changeSystemPrinter("install"));
	el.printerUninstallButton.addEventListener("click", () => void changeSystemPrinter("uninstall"));
	el.printerListenAddr.addEventListener("input", () => {
		syncVirtualPrinterPresetButtons();
		restoreAppearanceStatus("printer");
	});
	el.printerListenAddr.addEventListener("keydown", event => {
		if (event.key === "Enter") {
			event.preventDefault();
			event.target.blur();
		}
	});
	el.appearancePanel.addEventListener("close", () => {
		clearAppearanceIdleStatus();
		applyCompatibilitySettings(readCompatibilityControls());
		if (nativeHost && virtualPrinterState && !virtualPrinterState.external && (el.printerListenAddr.value.trim() || "127.0.0.1:8631") !== (virtualPrinterState.listenAddress || "127.0.0.1:8631")) {
			void applyVirtualPrinterSettings();
		}
	});
	el.compatibilityStampOpacity?.addEventListener("keydown", event => {
		if (event.key === "Enter") {
			event.preventDefault();
			event.target.blur();
		}
	});
	window.addEventListener("storage", event => {
		if (nativeHost || event.key !== window.ofdgoConfig.storageKey && event.key !== null) return;
		applyCompatibilitySettings(loadCompatibilitySettings(), false);
	});
	documentDialogs = new DocumentDialogs({document, titlebar: el.documentTitleBar,
		targets: () => [...document.body.children].filter(node => node !== el.documentTitleBar),
		onOpen: () => { tableController.closeGridPopover(); closeFloatingMediaPlayers(); }});
	for (const panel of document.querySelectorAll("dialog.form-dialog")) if (panel !== el.printPanel) documentDialogs.register(panel, {persistent: panel === batchElements.Panel, backdropClose: panel === el.exportPanel});
	const bootTab = documentTab();
	documentDialogs.setOwner(bootTab);
	const openSeq = bootTab.state.openSeq;
	setBusy(true, "正在准备引擎", 8, STATUS.engine, bootTab);
	try {
		if (nativeHost) {
			nativeHost.bridge.on("ofdgo.window", applyTitleBarInfo);
			nativeHost.bridge.on("ofdgo.closing", () => closeWorkspace().catch(err => showError(err, false)));
			nativeHost.bridge.on("ofdgo.closing.aborted", restoreCloseProtection);
			new ResizeObserver(updateTitleBarRegions).observe(el.documentTitleBar);
			const configTask = nativeHost.call("config.query", {}).then(stored => applyCompatibilitySettings(stored?.compatibility, false)).catch(() => {});
			const windowInfoTask = nativeHost.call("window.info", {}).then(applyTitleBarInfo).catch(() => {});
			const wasmTask = ensureTabEngine(bootTab);
			const fontsTask = fontManager.restore().then(() => true, () => false);
			const permTask = fontManager.refreshPermission().catch(() => {});
			const [, fontsRestored] = await Promise.all([wasmTask, fontsTask, configTask]);
			updateFontSummary();
			renderFontList();
			updateControls();
			updateLocalFontButton();
			if (isForegroundDocument(bootTab) && openSeq === bootTab.state.openSeq && !bootTab.state.doc && !bootTab.opening) {
				setEmpty("选择 OFD、PDF、XPS 文件");
				setStatus(fontsRestored ? STATUS.ready : "字体读取失败");
				setBusy(false, "", 0, "", bootTab);
			}
			void loadExportFormats(bootTab).catch(() => {});
			void permTask;
			void windowInfoTask;
			await nativeHost.start(openNativeFiles, error => showError(error, !state.doc));
			watchApplicationUpdates();
			return;
		}
		const wasmTask = ensureTabEngine(bootTab);
		const fontsTask = fontManager.restore().then(() => true, () => false);
		const permTask = fontManager.refreshPermission().catch(() => {});
		if (isForegroundDocument(bootTab) && openSeq === bootTab.state.openSeq) setProgress("正在准备引擎", 8, STATUS.engine);
		const [, fontsRestored] = await Promise.all([wasmTask, fontsTask]);
		updateFontSummary();
		renderFontList();
		updateControls();
		updateLocalFontButton();
		if (isForegroundDocument(bootTab) && openSeq === bootTab.state.openSeq && !bootTab.state.doc && !bootTab.opening) {
			setEmpty("选择 OFD、PDF、XPS 文件");
			setStatus(fontsRestored ? STATUS.ready : "字体读取失败");
			setBusy(false, "", 0, "", bootTab);
		}
		void loadExportFormats(bootTab).catch(() => {});
		void permTask;
		const runOffline = () => { void prepareOffline(); };
		if (typeof requestIdleCallback === "function") requestIdleCallback(runOffline, { timeout: 2000 });
		else setTimeout(runOffline, 800);
		if ("launchQueue" in window) {
			let opening = Promise.resolve();
			window.launchQueue.setConsumer(({ files }) => {
				if (!files.length) {
					return;
				}
				opening = opening.then(async () => {
					for (const file of files) await openOFD(await file.getFile(), null, file);
				}).catch((err) => showError(err, !state.doc));
			});
		}
		try {
			const remote = remoteDocumentOptions(window.location.hash);
			if (remote && isForegroundDocument(bootTab) && openSeq === bootTab.state.openSeq) await openOFD({ name: remote.name }, remote);
		} catch (err) {
			if (isForegroundDocument(bootTab) && openSeq === bootTab.state.openSeq) showError(err, !state.doc);
		}
	} catch (err) {
		if (isForegroundDocument(bootTab) && openSeq === bootTab.state.openSeq) {
			setStatus("引擎加载失败");
			setEmpty(String(err.message || err));
			setBusy(false, "", 0, "", bootTab);
		}
		return;
	}
}

async function openNativeDocument(file) {
	let retained = false;
	try {
		retained = await openOFD(file);
	} catch (error) {
		showError(error, !state.doc);
	} finally {
		if (!retained) await nativeHost.discardFiles([file]);
	}
}

async function openNativeFiles(files, launch = false) {
	if (launch) {
		for (let i = 0; i < files.length; i++) {
			while (!workspace.closing && (workspace.switching || batchElements.Panel.open || documentDialogs.applicationOpen())) {
				await waitLaunchRetry(100);
			}
			if (workspace.closing) {
				await nativeHost.discardFiles(files.slice(i));
				return;
			}
			await openNativeDocument(files[i]);
		}
		return;
	}
	let retained = [];
	try {
		if (batchElements.Panel.open && !batch.running && !workspace.closing && !documentDialogs.applicationOpen()) {
			retained = files.filter(isDocumentFile);
			addBatchFiles(files);
			return;
		}
		if (workspace.closing || document.body.hasAttribute("data-busy") || formDialogOpen() || documentDialogs.applicationOpen()) {
			setStatus("请等待当前操作完成");
			return;
		}
		for (const file of files) {
			if (workspace.closing) break;
			if (await openOFD(file)) retained.push(file);
		}
	} finally {
		await nativeHost.discardFiles(files.filter(file => !retained.includes(file)));
	}
}

async function registerOffline() {
	const scope = new URL("./", location.href).href;
	let registration = await navigator.serviceWorker.getRegistration(scope);
	if (!registration || registration.scope !== scope) {
		registration = await navigator.serviceWorker.register("./ofdgo_work.js", { updateViaCache: "none" });
	}
	const worker = registration.active || registration.installing || registration.waiting;
	await waitForWorker(worker, "activated");
	return registration;
}

async function prepareOffline() {
	if (nativeHost) {
		return true;
	}
	if (!window.isSecureContext || !("serviceWorker" in navigator) || !("caches" in window) || !("locks" in navigator)) {
		return true;
	}
	let checksum = "";
	try {
		const registration = await registerOffline();
		const result = await requestOffline(registration.active, "prepare");
		if (navigator.storage?.persist) {
			navigator.storage.persist().catch(() => false);
		}
		checksum = result.checksum || "";
		if (!checksum) {
			checksum = await applicationChecksum("./ofdgo.js").catch(() => "") || "";
		}
	} catch {
	}
	watchApplicationUpdates(checksum);
	el.refreshAppButton.disabled = false;
	return true;
}

async function applicationChecksum(path, options) {
	const response = await fetch(path, { ...options, signal: AbortSignal.timeout(10000) });
	try {
		return response.ok && !response.redirected ? response.headers.get("X-OFDGo-Checksum") : null;
	} finally {
		await response.body?.cancel();
	}
}

function watchApplicationUpdates(checksum) {
	const cooldown = 6 * 60 * 60 * 1000;
	let checking = false;
	let retry = false;
	let lastChecked = 0;
	async function check(force = false) {
		const manual = force === true;
		if (checking) {
			if (manual) retry = true;
			return;
		}
		if (document.hidden || !nativeHost && !navigator.onLine) {
			return;
		}
		if (!manual && lastChecked && Date.now() - lastChecked < cooldown) {
			return;
		}
		checking = true;
		lastChecked = Date.now();
		try {
			if (!nativeHost && !checksum) {
				if (!navigator.serviceWorker.controller) return;
				checksum = await applicationChecksum("./ofdgo.js");
				if (!checksum) return;
			}
			const latest = nativeHost ? await nativeHost.call("update.check", {}) : await applicationChecksum("./", { method: "HEAD", cache: "no-store" });
			if (nativeHost) {
				const hidden = !latest;
				if (el.refreshAppButton.hidden !== hidden) {
					el.refreshAppButton.hidden = hidden;
					updateTitleBarRegions();
				}
			} else if (latest) {
				el.refreshAppButton.hidden = latest === checksum;
				updateTitleBarIcons();
			}
		} catch {
		} finally {
			checking = false;
			if (retry) {
				retry = false;
				check(true);
			}
		}
	}
	window.addEventListener("online", () => check(true));
	window.addEventListener("focus", check);
	window.addEventListener("pageshow", check);
	document.addEventListener("visibilitychange", check);
	check();
}

function waitForWorker(worker, target) {
	return new Promise((resolve, reject) => {
		if (!worker) {
			reject(new Error("离线服务未就绪"));
			return;
		}
		const timer = setTimeout(() => {
			finish(new Error("更新等待超时"));
		}, 30000);
		function finish(error) {
			clearTimeout(timer);
			worker.removeEventListener("statechange", changed);
			if (error) reject(error);
			else resolve();
		}
		function changed() {
			if (worker.state === target || worker.state === "activated") {
				finish();
			} else if (worker.state === "redundant") {
				finish(new Error("离线启动失败"));
			}
		}
		worker.addEventListener("statechange", changed);
		changed();
	});
}

function requestOffline(worker, type) {
	return new Promise((resolve, reject) => {
		if (!worker) {
			reject(new Error("离线服务未就绪"));
			return;
		}
		const channel = new MessageChannel();
		const timer = setTimeout(() => {
			close();
			reject(new Error("更新等待超时"));
		}, 180000);
		function close() {
			clearTimeout(timer);
			channel.port1.close();
			worker.removeEventListener("statechange", changed);
		}
		function changed() {
			if (worker.state === "redundant") {
				close();
				reject(new Error("离线服务中断"));
			}
		}
		channel.port1.onmessage = ({ data }) => {
			close();
			if (data.ok) {
				resolve(data);
			} else {
				reject(new Error(data.error));
			}
		};
		worker.addEventListener("statechange", changed);
		try {
			worker.postMessage({ type }, [channel.port2]);
		} catch (err) {
			close();
			channel.port2.close();
			reject(err);
		}
		changed();
	});
}

async function refreshApplication() {
	if (nativeHost) {
		try { await nativeHost.call("update.open", {}); }
		catch (err) { showError(err, false); }
		return;
	}
	if (state.exporting || document.body.hasAttribute("data-busy")) {
		return;
	}
	if (workspace.tabs.some(tab => tab.state.saving)) {
		setStatus("文档正在保存，请稍后更新");
		return;
	}
	if (!navigator.onLine) {
		setStatus("离线，联网后重试");
		return;
	}
	const temporaryFonts = fontManager.userFonts.some((font) => font.source === "upload");
	const dirty = state.dirty || workspace.tabs.some(tab => tab.state.dirty);
	const message = [dirty ? "文档尚未保存，刷新将丢失更改" : "刷新后需重新打开文件", temporaryFonts ? "未保存字体需重新添加" : ""].filter(Boolean).join("\n");
	if ((workspace.tabs.some(tab => tab.state.doc || tab.state.ofdBytes) || temporaryFonts) && !await requestConfirmation(message, null)) {
		return;
	}
	setBusy(true, "正在更新应用", null, "正在更新应用");
	el.refreshAppButton.disabled = true;
	const panels = document.querySelectorAll(".document-titlebar, .toolbar-frame, .workspace");
	panels.forEach((panel) => { panel.inert = true; });
	try {
		if (navigator.storage?.persist) {
			navigator.storage.persist().catch(() => false);
		}
		const scope = new URL("./", location.href).href;
		await navigator.locks.request(`ofdgo:${scope}:refresh`, { ifAvailable: true }, async (lock) => {
			if (!lock) {
				throw new Error("其他页面正在更新");
			}
			const registration = await registerOffline();
			let timer;
			try {
				await Promise.race([registration.update(), new Promise((resolve, reject) => {
					timer = setTimeout(() => reject(new Error("更新等待超时")), 30000);
				})]);
			} finally {
				clearTimeout(timer);
			}
			if (registration.installing) {
				await waitForWorker(registration.installing, "installed");
			}
			const worker = registration.waiting || registration.active;
			await requestOffline(worker, "refresh");
			await waitForWorker(worker, "activated");
			window.removeEventListener("beforeunload", warnUnsaved);
			location.reload();
		});
	} catch (err) {
		setStatus(err.message === "其他页面正在更新" ? err.message : "更新失败，请重试");
	} finally {
		panels.forEach((panel) => { panel.inert = false; });
		el.refreshAppButton.disabled = false;
		setBusy(false);
	}
}

async function loadExportFormats(targetTab = null) {
	const tab = targetTab && !targetTab.closed && targetTab.state.ready && !targetTab.state.wasmExited ? targetTab : documentTab();
	if (!tab || tab.closed || !tab.state.ready || tab.state.wasmExited) return;
	const [outputFormats, exportFormats] = await Promise.all([
		callTabWASM(tab, "ofdgoOutputFormats"),
		callTabWASM(tab, "ofdgoExportFormats"),
	]);
	batch.formats = outputFormats || [];
	batchElements.Format.replaceChildren(...batch.formats.map(format => new Option(format.label, format.value)));
	updateBatchControls();
	const formats = exportFormats || [];
	for (const entry of workspace.tabs) entry.state.exportFormats = formats;
	state.exportFormats = formats;
	const previousFormat = el.exportFormat.value;
	el.exportFormat.replaceChildren();
	for (const format of formats) {
		const option = document.createElement("option");
		option.value = format.value;
		option.textContent = format.label;
		el.exportFormat.append(option);
	}
	if (formats.length) {
		el.exportFormat.value = formats.some((format) => format.value === previousFormat) ? previousFormat : formats[0].value;
	}
	updateDPIControl();
	updateControls();
}

async function ensureWASM() {
	return ensureTabEngine(documentTab());
}

async function ensureTabEngine(tab) {
	if (tab.closed) throw new Error("文档已关闭");
	if (tab.state.ready && !tab.state.wasmExited) {
		return;
	}
	if (!tab.promise) {
		tab.promise = (async () => {
			await loadWASM(tab);
			if (!tab.closed) {
				const sentCompatibility = compatibilitySettings;
				await callTabWASM(tab, "ofdgoSetCompatibility", compatibilityPayload(sentCompatibility));
				if (!tab.closed) tab.compatibilityPending = !sameCompatibilitySettings(compatibilitySettings, sentCompatibility);
			}
		})().finally(() => {
			tab.promise = null;
		});
	}
	await tab.promise;
}

async function loadWASM(tab = documentTab()) {
	const state = tab.state;
	const wasmSeq = state.wasmSeq + 1;
	state.wasmSeq = wasmSeq;
	state.ready = false;
	state.wasmExited = false;
	await new Promise((resolve, reject) => {
		tab.rejectLoad = reject;
		const worker = createEngineWorker({pages: true});
		tab.worker = worker;
		if (workspace.active === tab) wasmWorker = worker;
		const fail = (err) => {
			markWASMExited(wasmSeq, err, tab);
			reject(err);
		};
		worker.onerror = (event) => fail(new Error(event.message || "引擎加载失败"));
		worker.onmessageerror = () => fail(new Error("引擎通信失败"));
		worker.onmessage = async ({ data }) => {
			if (worker !== tab.worker || tab.closed) {
				if (nativeHost && data?.data) nativeHost.release(data.data, { temporaryOnly: true }).catch(() => {});
				return;
			}
			const visible = isForegroundDocument(tab);
			if (data.type === "progress") tab.progress = {text: data.text, percent: data.percent};
			if (data.type === "font") {
				try {
					const request = data.id != null ? wasmRequests.get(data.id) : null;
					const localFonts = request?.tab === tab && request.localFonts ? request.localFonts : fontManager.localEntries();
					const font = localFonts?.get(data.name);
					if (!font) throw new Error("系统字体不可用");
					const bytes = await readTabFontData(tab, font);
					if (worker === tab.worker && !tab.closed) worker.postMessage({ type: "font", request: data.request, bytes });
				} catch (err) {
					if (worker === tab.worker && !tab.closed) worker.postMessage({ type: "font", request: data.request, error: err.message });
				}
				return;
			}
			if (data.type === "progress") {
				if (visible) setProgress(data.text, data.percent);
			} else if (data.type === "conversion") {
				const request = wasmRequests.get(data.id);
				if (request?.name === "ofdgoLoadSource") {
					for (const pending of wasmRequests.values()) if (pending.tab === tab && pending.preparing) operationProgress(pending, data);
				} else if (request?.name === "ofdgoOpenSource") {
					const text = data.phase === "open" ? "正在读取文档" : data.phase === "pages" ? "正在整理页面" : "正在准备阅读";
					tab.progress = {text, percent:null};
					if (visible && !el.cancelExportButton.disabled) setProgress(text, null);
				}
			} else if (data.type === "export") {
				if (data.id === state.saveRequestID && state.saving && !state.exporting) {
					if (visible && data.stage === "save") el.cancelExportButton.disabled = true;
					return;
				}
				if (visible && wasmRequests.get(data.id)?.openSeq === state.openSeq && state.exporting) {
					if (data.stage === "save") {
						el.cancelExportButton.disabled = true;
						if (state.signing) el.signCancel.disabled = true;
						setProgress("正在写入文件", null);
					} else if (!el.cancelExportButton.disabled) {
						if (data.stage === "prepare") {
							const writing = data.phase?.startsWith("write.");
							const phase = writing ? data.phase.slice(6) : data.phase;
							const label = { open: "正在读取文档", convert: "正在转换文档", snapshot: "正在准备文档", ids: "正在检查标识", commit: "正在整理文档", fonts: "正在处理字体", pages: "正在处理页面", references: "正在检查引用", resources: "正在整理资源", compress: "正在压缩文件", write: "正在写入文件", sign: "正在签署文档", encrypt: "正在加密文档" }[phase] || (writing ? "正在写入文件" : "");
							setProgress(phase === "compress" && data.completed ? `${label} · 已处理 ${data.completed} 项` : phase === "convert" && data.total ? `${label} · ${data.completed} / ${data.total} 页` : label, data.total ? data.completed / data.total * 100 : null);
						} else if (data.completed === data.total) {
							setProgress("正在整理文件", null);
						} else {
							setProgress(`正在导出页面 · ${data.completed} / ${data.total} 页`, data.completed / data.total * 100);
						}
					}
				}
			} else if (data.type === "import") {
				if (visible && wasmRequests.get(data.id)?.openSeq === state.openSeq && state.imageImporting) {
					const text = data.phase === "commit" ? "正在完成导入" : `正在导入图片 · ${data.completed} / ${data.total} 张`;
					el.createStatus.textContent = text;
					setProgress(text, data.total ? data.completed / data.total * 100 : null);
					if (data.phase === "commit") el.createCancel.disabled = el.cancelExportButton.disabled = true;
					return;
				}
				if (visible && wasmRequests.get(data.id)?.openSeq === state.openSeq && state.importing && !el.importCancel.disabled) {
					const label = { ids: "正在检查标识", documents: "正在导入文档", pages: "正在导入页面", resources: "正在读取资源", commit: "正在完成导入" }[data.phase] || "正在导入文档";
					el.importStatus.textContent = data.total ? `${label} · ${data.completed} / ${data.total}${state.importDocumentMode ? "" : " 页"}` : label;
					setProgress(label, data.total ? data.completed / data.total * 100 : null);
					if (data.phase === "commit") el.importCancel.disabled = el.cancelExportButton.disabled = true;
				}
			} else if (data.type === "fonts") {
				if (visible && wasmRequests.get(data.id)?.openSeq === state.openSeq) {
					const label = state.fontProcessMode === 2 ? "正在外置字体" : "正在嵌入字体";
					setProgress(data.total ? `${label} · ${data.completed} / ${data.total}` : label, data.total ? data.completed / data.total * 100 : null);
				}
			} else if (data.type === "ready") {
				state.ready = true;
				tab.rejectLoad = null;
				resolve();
			} else if (data.type === "exit") {
				fail(new Error(data.error));
			} else {
				const request = wasmRequests.get(data.id);
				if (!request || request.tab !== tab) {
					if (nativeHost && data.data) nativeHost.release(data.data, { temporaryOnly: true }).catch(() => {});
					return;
				}
				if (data.code === "documentPending" && !request.canceled) { prepareOperation(data.id, request); return; }
				wasmRequests.delete(data.id);
				if (data.ok) {
					request.resolve(data.data);
				} else {
					const err = new Error(missingGlyphMessage(data.missingGlyphs) || (data.reasonCode === "layoutRequired" ? "跨段或换行修改需先设置段落排版" : data.error));
					err.code = data.code;
					if (data.errorName) err.name = data.errorName;
					err.missingGlyphs = data.missingGlyphs;
					if (data.canceled || request.canceled) {
						err.name = "AbortError";
					}
					request.reject(err);
				}
			}
		};
	});
}

function markWASMExited(wasmSeq = state.wasmSeq, err, tab = documentTab()) {
	const state = tab.state;
	if (wasmSeq !== state.wasmSeq) {
		return;
	}
	state.ready = false;
	tab.rejectLoad?.(err || new Error("引擎运行中断"));
	tab.rejectLoad = null;
	if (isForegroundDocument(tab)) clearSecurityForms();
	state.wasmExited = true;
	if (err) tab.status = state.editorInfo ? "引擎中断，未保存内容无法恢复" : "引擎运行中断";
	const stopped = tab.worker?.terminate();
	tab.worker = null;
	if (workspace.active === tab) wasmWorker = null;
	for (const [id, request] of wasmRequests) {
		if (request.tab !== tab) continue;
		wasmRequests.delete(id);
		request.reject(err || new Error("引擎运行中断"));
	}
	if (!isForegroundDocument(tab) || workspace.active !== tab) return stopped;
	if (err) {
		setStatus(tab.status);
	}
	updateControls();
	if (err) scheduleWASMRecovery();
	return stopped;
}

function scheduleWASMRecovery() {
	if (!state.ofdBytes || state.editorInfo || state.wasmRecovering || state.wasmRecoveries >= 2) {
		return;
	}
	const tab = documentTab();
	window.clearTimeout(wasmRecoveryTimer);
	wasmRecoveryTimer = window.setTimeout(() => {
		if (workspace.active === tab && !workspace.switching && !tab.opening) recoverWASM();
	}, 0);
}

async function recoverWASM() {
	const tab = documentTab(), state = tab.state;
	if (!state.wasmExited || state.editorInfo || state.wasmRecovering || !state.ofdBytes) {
		return;
	}
	state.wasmRecovering = true;
	state.wasmRecoveries += 1;
	const openSeq = advanceDocumentSequence();
	setBusy(true, "正在恢复引擎", 18, STATUS.recovering, tab);
	try {
		await openDocument({
			pageIndex: state.pageIndex,
			documentIndex: state.doc?.documentIndex,
			versionID: state.doc?.documentVersion,
			fitMode: state.fitMode || "width",
			scale: state.scale,
			skipAutoFonts: true,
			openSeq,
		});
	} catch (err) {
		if (openSeq === state.openSeq) {
			showError(err, !state.doc);
		}
	} finally {
		state.wasmRecovering = false;
		setBusy(false, "", 0, "", tab);
	}
}

const MAX_REMOTE_DOCUMENT_BYTES = 256 * 1024 * 1024;

function remoteDocumentOptions(hash) {
	if (nativeHost) return null;
	const params = new URLSearchParams(hash.replace(/^#/, ""));
	for (const key of ["url", "name", "page"]) {
		if (params.getAll(key).length > 1) throw new Error(`重复的链接参数：${key}`);
	}
	if (!params.has("url")) return null;
	let url;
	try { url = new URL(params.get("url")); } catch { throw new Error("文件地址无效"); }
	if (!["http:", "https:"].includes(url.protocol) || url.username || url.password) throw new Error("文件地址必须为不含账号密码的 HTTP 或 HTTPS 地址");
	if (window.location.protocol === "https:" && url.protocol !== "https:") throw new Error("请使用 HTTPS 文件地址");
	const page = params.get("page") || "1";
	return { url: url.href, name: params.get("name") || "", pageIndex: /^[1-9]\d*$/.test(page) ? Math.min(Number(page), Number.MAX_SAFE_INTEGER) - 1 : 0 };
}

function remoteDocumentName(name) {
	return String(name || "").split(/[\\/]/).pop().replace(/[\u0000-\u001f\u007f]/g, "").trim();
}

async function downloadRemoteDocument(options, tab = documentTab(), controller = new AbortController()) {
	if (nativeHost) throw new Error("桌面端不支持自动拉取远程文档");
	tab.download = controller;
	if (isForegroundDocument(tab)) {
		remoteDownload = controller;
		el.cancelExportButton.hidden = false;
		el.cancelExportButton.disabled = false;
	}
	setProgress("正在下载文档", null, "", tab);
	try {
		const response = await fetch(options.url, { mode: "cors", credentials: "omit", referrerPolicy: "no-referrer", cache: "no-store", signal: controller.signal });
		if (!response.ok) throw new Error(`文件下载失败（HTTP ${response.status}）`);
		const total = Number(response.headers.get("Content-Length")) || 0;
		if (total > MAX_REMOTE_DOCUMENT_BYTES) {
			await response.body?.cancel?.().catch(() => {});
			throw new Error("远程文档超出 256 MB 大小限制");
		}
		if (!response.body) throw new Error("下载内容为空");
		const chunks = [];
		let received = 0;
		const reader = response.body.getReader();
		try {
			while (true) {
				const { done, value } = await reader.read();
				if (done) break;
				received += value.byteLength;
				if (received > MAX_REMOTE_DOCUMENT_BYTES) {
					await reader.cancel().catch(() => {});
					throw new Error("远程文档超出 256 MB 大小限制");
				}
				chunks.push(value);
				setProgress(`正在下载文档 · ${(received / 1048576).toFixed(1)} MB`, total > 0 && received <= total ? received / total * 20 : null, "", tab);
			}
		} finally { reader.releaseLock(); }
		controller.signal.throwIfAborted();
		const disposition = response.headers.get("Content-Disposition") || "";
		let supplied = /(?:^|;)\s*filename\*=UTF-8'[^']*'([^;]+)/i.exec(disposition)?.[1];
		if (supplied) { try { supplied = decodeURIComponent(supplied.trim()); } catch { supplied = ""; } }
		if (!supplied) supplied = /(?:^|;)\s*filename\s*=\s*(?:"((?:[^"\\]|\\.)*)"|([^;]*))/i.exec(disposition)?.slice(1).find(value => value !== undefined)?.replace(/\\(.)/g, "$1");
		let pathName = new URL(response.url || options.url).pathname.split("/").pop();
		try { pathName = decodeURIComponent(pathName); } catch { pathName = ""; }
		const name = remoteDocumentName(options.name) || remoteDocumentName(supplied) || remoteDocumentName(pathName);
		return { file: new Blob(chunks), name };
	} catch (err) {
		if (err instanceof TypeError) throw new Error("下载失败，请检查网络、链接及跨域配置");
		throw err;
	} finally {
		tab.download = null;
		if (isForegroundDocument(tab) && remoteDownload === controller) {
			remoteDownload = null;
			el.cancelExportButton.hidden = true;
		}
	}
}

async function quickDetectPDFFormat(source) {
	if (!source) return "";
	let header = null;
	if (source instanceof Blob) {
		if (source.size < 5) return "";
		header = new Uint8Array(await source.slice(0, 16).arrayBuffer());
	} else if (ArrayBuffer.isView(source)) {
		if (source.byteLength < 5) return "";
		header = new Uint8Array(source.buffer, source.byteOffset, Math.min(16, source.byteLength));
	} else {
		return "";
	}
	for (let i = 0; i <= header.length - 5; i++) {
		if (header[i] === 0x25 && header[i + 1] === 0x50 && header[i + 2] === 0x44 && header[i + 3] === 0x46 && header[i + 4] === 0x2D) {
			return "pdf";
		}
	}
	return "";
}

async function openOFD(file, remote = null, handle = file?.handle) {
	if (workspace.closing || !file) {
		await releaseNative([file, handle]);
		return;
	}
	if (!remote && !isDocumentFile(file)) {
		el.ofdInput.value = "";
		await releaseNative([file, handle]);
		showError(new Error("选择 OFD、PDF、XPS 文件"), !state.doc);
		return;
	}
	const previous = documentTab();
	const tab = createDocumentTab();
	copyApplicationPreferences(tab.state);
	const request = {controller: new AbortController(), files: [file, handle]};
	tab.opening = request;
	tab.state.fileName = file.name || remote?.name || STATUS.opening;
	tab.status = STATUS.opening;
	const previousIndex = workspace.tabs.indexOf(previous);
	const replacePrevious = previousIndex >= 0 && !workspace.switching && !previous.closed && !previous.replacing
		&& !previous.closing && !previous.state.doc && !previous.opening && !previous.state.dirty && !previous.error
		&& !documentDialogs?.current(previous)?.stack.length;
	if (replacePrevious) {
		previous.replacing = true;
		workspace.tabs[previousIndex] = tab;
	} else {
		workspace.tabs.push(tab);
	}
	const current = () => !tab.closed && tab.opening === request && !request.controller.signal.aborted;
	let accepted = false;
	try {
		setBusy(true, "正在读取文档", 10, STATUS.opening, tab);
		const activated = await activateDocumentTab(tab);
		if (replacePrevious) {
			if (!activated && workspace.active === previous && !previous.closed) {
				previous.replacing = false;
				const currentIndex = workspace.tabs.indexOf(tab);
				if (currentIndex >= 0) workspace.tabs[currentIndex] = previous;
				await releaseDocumentTab(tab);
				renderDocumentTabs();
				return false;
			}
			if (workspace.active !== previous) {
				await releaseDocumentTab(previous);
			}
		}
		renderDocumentTabs();
		if (!current()) return;
		const downloaded = remote ? await downloadRemoteDocument(remote, tab, request.controller) : null;
		if (!current()) return;
		await ensureTabEngine(tab);
		if (!current()) return;
		const source = downloaded ? downloaded.file : file;
		const quickFormat = await quickDetectPDFFormat(source);
		if (!current()) return;
		const format = quickFormat || await callTabWASM(tab, "ofdgoDetectFormat", source);
		if (!current()) return;
		const rawBytes = await documentBytes(source);
		const bytes = !nativeHost && ArrayBuffer.isView(rawBytes) ? new Blob([rawBytes]) : rawBytes;
		tab.state.ofdBytes = bytes;
		tab.state.sourceFile = !nativeHost && bytes instanceof File ? bytes : null;
		tab.state.sourceHandle = !nativeHost && !remote && handle ? handle : null;
		const external = ["pdf", "xps", "oxps"].includes(format);
		tab.state.sourceFormat = external ? format : "";
		const name = (downloaded ? downloaded.name : file.name) || `ofdgo.${format}`;
		let convertedDoc;
		if (!current()) {
			return;
		}
		if (external) {
			setProgress("正在转换文档", 25, "", tab);
			await ensureTabEngine(tab);
			if (!current()) return;
			let converted;
			try {
				converted = await openWithCredentials(await fontManager.files(fontManager.userFonts), tab.state.openSeq, bytes, false, true, tab);
			} finally {
				if (current()) {
					tab.state.exportRequestID = 0;
					if (isForegroundDocument(tab)) el.cancelExportButton.hidden = true;
				}
			}
			if (!current()) return;
			convertedDoc = converted;
		}
		await ensureTabEngine(tab);
		if (!current()) return;
		const doc = convertedDoc || await openWithCredentials(await fontManager.files(fontManager.userFonts), tab.state.openSeq, bytes, false, false, tab);
		if (!current()) return;
		tab.state.saveHandle = format === "ofd" && !remote ? handle || null : null;
		tab.state.saveStamp = tab.state.saveHandle && !nativeHost ? {size: file.size, modified: file.lastModified} : null;
		tab.state.conversionWarnings = [];
		tab.state.fileName = (name || "ofdgo.ofd").replace(/\.(pdf|xps|oxps)$/i, ".ofd");
		if (remote && !/\.ofd$/i.test(tab.state.fileName)) tab.state.fileName += ".ofd";
		tab.state.doc = doc;
		tab.state.pageIndex = remote?.pageIndex || 0;
		tab.initialLoad = true;
		tab.opening = null;
		tab.busy = false;
		accepted = true;
		if (isForegroundDocument(tab)) {
			const openSeq = tab.state.openSeq;
			let activeDoc = doc;
			if (tab.compatibilityPending && !tab.state.saving && !tab.state.wasmExited) {
				const sentCompatibility = compatibilitySettings;
				const compatResult = await callTabWASM(tab, "ofdgoSetCompatibility", compatibilityPayload(sentCompatibility));
				if (tab.closed || openSeq !== tab.state.openSeq) return;
				if (sameCompatibilitySettings(compatibilitySettings, sentCompatibility)) tab.compatibilityPending = false;
				if (compatResult?.reloaded && compatResult.doc) activeDoc = tab.state.doc = normalizeDocument(compatResult.doc);
			}
			if (isForegroundDocument(tab) && openSeq === tab.state.openSeq) {
				await openDocument({doc: activeDoc, pageIndex: tab.state.pageIndex, activateActions: true, resetScroll: true, openSeq});
				if (isForegroundDocument(tab) && openSeq === tab.state.openSeq) tab.initialLoad = false;
			}
		}
		else tab.status = "文档已打开";
		if (tab.state.sourceFormat) completeSource(tab);
	} catch (err) {
		if (current()) {
			tab.error = err.name === "AbortError" ? "打开已取消" : err.message;
			tab.status = tab.error;
			if (isForegroundDocument(tab)) { setStatus(tab.status); setEmpty(tab.error); }
		}
	} finally {
		if (tab.opening === request) tab.opening = null;
		if (!accepted && !tab.closed) setBusy(false, "", 0, "", tab);
		renderDocumentTabs();
		const source = tab.state.ofdBytes;
		if (!accepted) {
			if (tab.worker) await markWASMExited(tab.state.wasmSeq, null, tab);
			tab.state.ofdBytes = null;
			tab.state.sourceFile = null;
			tab.state.sourceHandle = null;
			await releaseNative([source, file, handle], tab);
		} else if (handle && handle !== tab.state.saveHandle) {
			await releaseNative(handle);
		}
	}
	return accepted;
}

function isDocumentFile(file) {
	return /\.(ofd|pdf|xps|oxps)$/i.test(file.name || "");
}

async function openSelectedFonts(event) {
	const tab = documentTab();
	if (tab.fontTask || document.body.hasAttribute("data-busy")) {
		return;
	}
	const input = event.currentTarget;
	const allFiles = Array.from(input.files || []);
	const files = allFiles.filter((file) => (
		!input.webkitdirectory || /\.(ttf|otf|ttc|otc)$/i.test(file.name)
	));
	input.value = "";
	if (!files.length) {
		await releaseNative(allFiles);
		setStatus("暂无字体文件");
		return;
	}
	tab.fontTask = true;
	setBusy(true, "正在读取字体", 10, STATUS.fonts, tab);
	try {
		const fonts = [];
		for (let i = 0; i < files.length; i += 1) {
			setProgress(`正在读取字体 · ${i + 1} / ${files.length}`, 10 + Math.round(i / files.length * 60), "", tab);
			const file = files[i];
			fonts.push(fontManager.record(file.name, new Uint8Array(await file.arrayBuffer()), "upload"));
		}
		const { saved, changed } = await fontManager.add(fonts);
		if (changed) {
			await applyFontChange(tab);
			if (isForegroundDocument(tab) && resourceElements.Panel.open) await resourceTask(loadManagedResources);
			if (isForegroundDocument(tab) && settingsElements.Panel.open && settings.invoice) {
				await loadEditorFonts();
				if (isForegroundDocument(tab)) renderDocumentSettings();
			}
		}
		tab.status = saved ? "字体已保存" : "字体未保存，仅本次可用";
		if (isForegroundDocument(tab)) setStatus(tab.status);
	} catch (err) {
		tab.status = err.message;
		if (isForegroundDocument(tab)) showError(err, false);
	} finally {
		await releaseNative(allFiles);
		tab.fontTask = false;
		setBusy(false, "", 0, "", tab);
	}
}

async function loadLocalFonts() {
	const tab = documentTab(), state = tab.state;
	if (tab.fontTask || document.body.hasAttribute("data-busy")) {
		return;
	}
	if (!fontManager.canReadLocal()) {
		setStatus("浏览器不支持系统字体");
		return;
	}
	tab.fontTask = true;
	setBusy(true, state.doc ? "正在匹配字体" : "正在请求授权", 12, state.doc ? STATUS.fonts : "正在请求授权", tab);
	try {
		await nextFrame();
		const available = await fontManager.queryLocal();
		if (tab.closed) return;
		if (!state.doc) {
			tab.status = available.length ? `已授权${available.length}种字体` : "暂无系统字体";
			if (isForegroundDocument(tab)) setStatus(tab.status);
			return;
		}
		if (await loadDocumentLocalFonts(available, undefined, tab)) {
			await applyFontChange(tab);
		}
	} catch (err) {
		tab.status = err?.name === "NotAllowedError" ? "系统字体未授权" : err?.name === "SecurityError" ? "点击系统字体可自动匹配" : String(err.message || err);
		if (isForegroundDocument(tab)) setStatus(tab.status);
	} finally {
		tab.fontTask = false;
		setBusy(false, "", 0, "", tab);
	}
}

async function requestLocalFontsBeforeOpen() {
	const tab = documentTab();
	if (!fontManager.canReadLocal() || fontManager.catalogLoaded || fontManager.permission === "denied") {
		return;
	}
	if (tab.fontTask) return;
	tab.fontTask = true;
	setBusy(true, "正在请求授权", 12, "正在请求授权", tab);
	try {
		const available = await fontManager.queryLocal();
		tab.status = available.length ? `已授权${available.length}种字体` : "暂无系统字体";
		if (isForegroundDocument(tab)) setStatus(tab.status);
	} catch (err) {
		tab.status = err?.name === "NotAllowedError" ? "系统字体未授权" : err?.name === "SecurityError" ? "点击系统字体可自动匹配" : String(err.message || err);
		if (isForegroundDocument(tab)) setStatus(tab.status);
	} finally {
		tab.fontTask = false;
		setBusy(false, "", 0, "", tab);
	}
}

async function autoLoadDocumentLocalFonts(openSeq, tab = documentTab(), append = false, silent = false) {
	const state = tab.state;
	if (!state.doc?.fonts?.some((font) => !font.embedded) || !fontManager.canReadLocal() || fontManager.permission === "denied") {
		return false;
	}
	if (!silent) setProgress("正在匹配字体", 62, STATUS.fonts, tab);
	try {
		const available = fontManager.catalogLoaded ? fontManager.catalog : await (fontManager.catalogPromise || fontManager.queryLocal());
		if (tab.closed || openSeq !== state.openSeq) {
			return false;
		}
		return await loadDocumentLocalFonts(available, openSeq, tab, append, silent);
	} catch (err) {
		if (!silent) {
			tab.status = err?.name === "NotAllowedError" ? "系统字体未授权" : err?.name === "SecurityError" ? "点击系统字体可自动匹配" : String(err.message || err);
			if (isForegroundDocument(tab) && openSeq === state.openSeq) setStatus(tab.status);
		}
		return false;
	}
}

async function applySilentAutoFontChange(tab, openSeq) {
	const state = tab.state;
	for (const target of workspace.tabs) if (target !== tab) target.configurePending = true;
	if (!isForegroundDocument(tab) || openSeq !== state.openSeq || !state.doc) {
		if (!tab.closed) tab.configurePending = true;
		return false;
	}
	updateFontSummary();
	renderFontList();
	if (state.editing || hasPendingCanvasEdit(tab) || state.saving || state.exporting || !state.ready || state.wasmExited) {
		tab.configurePending = true;
		return false;
	}
	const previousFonts = new Map((state.doc.fonts || []).map(f => [f.id, `${f.status || ""}:${f.matched || ""}`]));
	const fonts = await fontManager.files(fontManager.records());
	if (!isForegroundDocument(tab) || openSeq !== state.openSeq || state.editing || hasPendingCanvasEdit(tab) || state.saving || state.exporting) {
		if (!tab.closed) tab.configurePending = true;
		return false;
	}
	const nextDoc = normalizeDocument(await callTabWASM(tab, "ofdgoConfigure", fonts, state.renderAnnotations, wasmCallOptions({ priority: 7, background: true })));
	if (!isForegroundDocument(tab) || openSeq !== state.openSeq || state.editing || hasPendingCanvasEdit(tab)) {
		if (!tab.closed) tab.configurePending = true;
		return false;
	}
	const sameGeometry = samePagesGeometry(state.doc, nextDoc);
	const affectedFonts = (nextDoc.fonts || []).some(f => previousFonts.get(f.id) !== `${f.status || ""}:${f.matched || ""}`);
	state.doc = nextDoc;
	const needsPageSource = !nativeHost && !state.editorInfo && !state.doc.encryption?.encrypted && Boolean(state.ofdBytes);
	tab.worker.configurePages?.(needsPageSource ? {
		file: state.ofdBytes, fonts, external: Boolean(state.sourceFormat), fontNames: state.sourceFormat ? [...fontManager.localEntries().keys()] : [], annotations: state.renderAnnotations, document: state.doc.documentIndex, version: state.doc.documentVersion, compatibility: compatibilityPayload()
	} : null);
	if (!sameGeometry) {
		pageView.layoutPages();
		pageView.layoutThumbnails();
	}
	renderMeta(true);
	if (!affectedFonts) return true;
	const viewport = el.viewerPanel.getBoundingClientRect();
	const visibleIndices = new Set([state.pageIndex]);
	const pairIdx = pageView.pairPageIndex(state.pageIndex);
	if (pairIdx >= 0) visibleIndices.add(pairIdx);
	for (const idx of state.visiblePages) {
		const bounds = pageView.pageShell(idx)?.getBoundingClientRect();
		if (bounds && bounds.bottom > viewport.top && bounds.top < viewport.bottom) visibleIndices.add(idx);
	}
	pageView.invalidatePagesForFontChange(visibleIndices);
	await Promise.all([...visibleIndices].map(async idx => {
		try {
			const page = await pageView.loadPageData(idx, { openSeq, priority: 3, refresh: true, view: true });
			if (openSeq !== state.openSeq || !isForegroundDocument(tab) || state.editing || !page) return;
			pageView.mountPageSVG(idx, page, openSeq);
			if (state.thumbnailWindow?.nodes.has(idx)) pageView.queueThumbPresentation(idx, openSeq);
		} catch {}
	}));
	if (openSeq === state.openSeq && isForegroundDocument(tab)) {
		pageView.releasePageResources(state);
		if (pageView.thumbnailsVisible()) {
			for (const idx of state.visibleThumbnails) {
				if (!visibleIndices.has(idx)) pageView.renderThumbnail(idx, openSeq);
			}
		}
	}
	return true;
}

async function runDocumentAutoLocalFonts(openSeq, tab = documentTab()) {
	const state = tab.state;
	if (!tab || tab.closed || !isForegroundDocument(tab) || !state.doc || openSeq !== state.openSeq) return false;
	if (tab.fontTask || document.body.hasAttribute("data-busy")) {
		tab.pendingAutoFonts = true;
		return false;
	}
	tab.pendingAutoFonts = false;
	tab.fontTask = true;
	try {
		const loaded = await autoLoadDocumentLocalFonts(openSeq, tab, true, true);
		if (loaded && isForegroundDocument(tab) && openSeq === state.openSeq) {
			return await applySilentAutoFontChange(tab, openSeq);
		}
		return false;
	} finally {
		tab.fontTask = false;
	}
}

async function runPendingAutoFonts(tab = documentTab()) {
	if (!tab || tab.closed || !tab.pendingAutoFonts || !isForegroundDocument(tab)) return;
	const state = tab.state;
	if (!state.doc || !state.ready || tab.opening || tab.editTask || tab.lightEditTask || tab.fontTask || document.body.hasAttribute("data-busy") || canvasEditor.input || canvasEditor.crop) return;
	if (state.sourceFormat && !state.sourceComplete && !state.editorInfo) return;
	tab.pendingAutoFonts = false;
	if (!fontManager.canReadLocal() || fontManager.permission === "denied") return;
	const openSeq = state.openSeq;
	if (state.doc.detailsPending || !state.doc.fonts?.length || state.doc.fonts.some(font => font.status === "pending")) {
		loadDocumentDetails(openSeq);
		return;
	}
	const needsLocalFonts = state.doc.fonts.some(font => font.used > 0 && !font.embedded && (font.status === "missing" || font.status === "fallback"));
	if (!needsLocalFonts) return;
	if (nativeHost || fontManager.permission === "granted" || fontManager.catalogLoaded || fontManager.catalogPromise) {
		await runDocumentAutoLocalFonts(openSeq, tab);
	} else if (fontManager.permission === "prompt" && !tab.error && !state.doc.detailsError) {
		setStatus("文档含未内嵌字体，可点击系统字体自动匹配");
	}
}

async function loadDocumentLocalFonts(available, openSeq, tab = documentTab(), append = false, silent = false) {
	const state = tab.state, wasmSeq = state.wasmSeq, doc = state.doc;
	const current = () => !tab.closed && wasmSeq === state.wasmSeq && doc === state.doc && (openSeq === undefined || openSeq === state.openSeq);
	if (!current()) return false;
	const docFonts = state.doc?.fonts || [];
	if (!docFonts.length || docFonts.every((font) => font.embedded)) {
		if (append) return false;
		tab.localFonts = [];
		if (!silent) {
			tab.status = docFonts.length ? "字体均已内嵌" : "暂无文档字体";
			if (isForegroundDocument(tab)) {
				fontManager.localFonts = tab.localFonts;
				setStatus(tab.status);
				updateFontSummary();
				renderFontList();
			}
		}
		return false;
	}
	const selected = await selectLocalFonts(available, tab);
	if (!current()) {
		return false;
	}
	const baseFonts = append ? (isForegroundDocument(tab) ? fontManager.localFonts : tab.localFonts) : [];
	const existing = new Set(baseFonts.map(font => font.name));
	const pending = selected.filter(item => !existing.has(fontManager.localName(item)));
	if (append && !pending.length) {
		return false;
	}
	const emptyStatus = available.length === 0 ? "暂无系统字体" : "暂无匹配字体";
	const loaded = new Array(pending.length);
	let cursor = 0;
	let completed = 0;
	const concurrency = Math.min(4, Math.max(1, pending.length));
	await Promise.all(Array.from({ length: concurrency }, async () => {
		while (current()) {
			const idx = cursor++;
			if (idx >= pending.length) break;
			const item = pending[idx];
			const data = await fontManager.read(item);
			if (!current()) return;
			loaded[idx] = fontManager.record(fontManager.localName(item), data, "browser");
			completed++;
			if (!silent) {
				setProgress(`正在读取字体 · ${completed} / ${pending.length}`, 20 + Math.round(completed / pending.length * 60), "", tab);
			}
		}
	}));
	if (!current()) return false;
	const fonts = [...baseFonts, ...loaded.filter(Boolean)];
	tab.localFonts = fonts;
	if (!silent) tab.status = fonts.length ? `已加载${fonts.length}种字体` : emptyStatus;
	if (isForegroundDocument(tab)) {
		fontManager.localFonts = fonts;
		if (!silent) setStatus(tab.status);
		updateFontSummary();
		renderFontList();
	} else tab.configurePending = true;
	return pending.length > 0;
}

async function selectLocalFonts(fonts, tab = documentTab()) {
	const manager = Object.create(fontManager);
	manager.localFonts = isForegroundDocument(tab) ? fontManager.localFonts : tab.localFonts;
	const available = manager.localEntries(fonts);
	const matched = await callTabWASM(tab, "ofdgoMatchFontFiles", [...available.keys()]);
	return [...new Set(matched.map((name) => available.get(name)))];
}

function scheduleFontSync() {
	state.fontSyncPending = true;
	syncUserFonts();
}

async function syncUserFonts() {
	const tab = documentTab(), state = tab.state;
	if (!state.ready || !state.fontSyncPending || state.fontSyncing || tab.fontTask || document.hidden || document.body.hasAttribute("data-busy") || document.activeElement?.classList.contains("font-name-input")) {
		return;
	}
	state.fontSyncPending = false;
	state.fontSyncing = true;
	let busy = false;
	try {
		const changed = await fontManager.restore();
		if (!changed) return;
		if (tab.closed || !isForegroundDocument(tab) || tab.fontTask || document.body.hasAttribute("data-busy")) {
			state.fontSyncPending = true;
			return;
		}
		tab.fontTask = true;
		busy = true;
		setBusy(true, "正在同步字体", null, "", tab);
		await applyFontChange(tab);
		if (isForegroundDocument(tab) && !state.doc) {
			setStatus(STATUS.ready);
		}
	} catch {
		tab.status = "字体读取失败";
		if (isForegroundDocument(tab)) setStatus(tab.status);
	} finally {
		state.fontSyncing = false;
		if (busy) {
			tab.fontTask = false;
			setBusy(false, "", 0, "", tab);
		}
	}
}

function updateFontSummary() {
	const fonts = fontManager.records();
	const total = fonts.length;
	const enabled = fonts.filter((font) => font.enabled).length;
	el.availableFontSummary.textContent = total ? `${enabled}/${total}` : "0";
}

async function applyFontChange(tab = documentTab()) {
	const state = tab.state;
	for (const target of workspace.tabs) if (target !== tab) target.configurePending = true;
	if (!isForegroundDocument(tab)) { if (!tab.closed) tab.configurePending = true; return; }
	updateFontSummary();
	renderFontList();
	if (!state.doc) {
		return;
	}
	if (hasPendingCanvasEdit(tab)) {
		const openSeq = state.openSeq;
		const fonts = await fontManager.files(fontManager.records());
		if (!isForegroundDocument(tab) || openSeq !== state.openSeq) { if (!tab.closed) tab.configurePending = true; return; }
		await callTabWASM(tab, "ofdgoConfigure", fonts, state.renderAnnotations);
		if (!isForegroundDocument(tab) || openSeq !== state.openSeq) { if (!tab.closed) tab.configurePending = true; return; }
		state.fontRenderPending = true;
		setStatus(pageStatus(state.pageIndex, state.doc.pageCount));
		return;
	}
	await refreshFontPreview(true, tab);
}

async function refreshFontPreview(fontsChanged, tab = documentTab()) {
	if (!isForegroundDocument(tab)) { if (!tab.closed) tab.configurePending = true; return; }
	const state = tab.state;
	state.fontRenderPending = false;
	if (state.pageWindow) pageView.syncCurrentPageFromScroll();
	const canRefreshInPlace = Boolean(!state.editing && state.doc && state.pageWindow && state.pageWindow.nodes.size > 0 && state.ready && !state.wasmExited);
	if (!canRefreshInPlace) {
		await openDocument({
			pageIndex: state.pageIndex,
			fitMode: state.fitMode,
			scale: state.scale,
			skipAutoFonts: true,
			reuseSession: true,
			fontsChanged,
			keepPreview: Boolean(state.editorInfo),
			previewScroll: { scrollLeft: el.viewerPanel.scrollLeft, scrollTop: el.viewerPanel.scrollTop },
		});
		return;
	}
	const openSeq = advanceDocumentSequence(true);
	const ownsLoading = tab.loadingSeq !== openSeq;
	if (ownsLoading) tab.loadingSeq = openSeq;
	const viewport = el.viewerPanel.getBoundingClientRect();
	const visibleSet = new Set([state.pageIndex]);
	for (const index of state.visiblePages) {
		const bounds = pageView.pageShell(index)?.getBoundingClientRect();
		if (bounds && bounds.bottom > viewport.top && bounds.top < viewport.bottom) visibleSet.add(index);
	}
	setBusy(true);
	let deferredRelease = false;
	try {
		const fonts = fontsChanged ? await fontManager.files(fontManager.records()) : null;
		if (openSeq !== state.openSeq || !isForegroundDocument(tab)) return;
		if (fontsChanged) {
			const doc = normalizeDocument(await callTabWASM(tab, "ofdgoConfigure", fonts, state.renderAnnotations));
			if (openSeq !== state.openSeq || !isForegroundDocument(tab)) return;
			const sameGeometry = samePagesGeometry(state.doc, doc);
			state.doc = doc;
			if (!sameGeometry) {
				await openDocument({
					doc,
					openSeq,
					pageIndex: Math.min(state.pageIndex, Math.max(0, doc.pageCount - 1)),
					fitMode: state.fitMode,
					scale: state.scale,
					skipAutoFonts: true,
					reuseSession: true,
					keepPreview: Boolean(state.editorInfo),
					previewScroll: { scrollLeft: el.viewerPanel.scrollLeft, scrollTop: el.viewerPanel.scrollTop },
				});
				return;
			}
		}
		const needsPageSource = !nativeHost && !state.editorInfo && !state.doc.encryption?.encrypted && Boolean(state.ofdBytes);
		const pageFonts = needsPageSource ? (fonts ?? await fontManager.files(fontManager.records())) : null;
		if (openSeq !== state.openSeq || !isForegroundDocument(tab)) return;
		tab.worker.configurePages?.(needsPageSource ? {
			file: state.ofdBytes, fonts: pageFonts, external: Boolean(state.sourceFormat), fontNames: state.sourceFormat ? [...fontManager.localEntries().keys()] : [], annotations: state.renderAnnotations, document: state.doc.documentIndex, version: state.doc.documentVersion, compatibility: compatibilityPayload()
		} : null);
		pageView.resetPageLoading();
		clearTabPageCaches(state, { releaseResources: false });
		deferredRelease = true;
		for (const [idx, shell] of state.pageWindow.nodes) {
			if (!visibleSet.has(idx) && shell.classList.contains("rendered")) pageView.unmountPage(idx);
		}
		if (state.thumbnailWindow) {
			for (const button of state.thumbnailWindow.nodes.values()) {
				const paper = button.querySelector(".thumb-paper");
				if (paper) delete paper.dataset.renderKey;
			}
		}
		let firstError = null;
		await Promise.all([...visibleSet].map(async index => {
			try {
				const page = await pageView.loadPageData(index, { openSeq, priority: 0, refresh: true });
				if (openSeq !== state.openSeq || !isForegroundDocument(tab) || !page) return;
				pageView.mountPageSVG(index, page, openSeq);
				if (state.thumbnailWindow?.nodes.has(index)) pageView.updateThumbnail(index, openSeq);
			} catch (err) {
				if (openSeq !== state.openSeq || !isForegroundDocument(tab)) return;
				pageView.unmountPage(index);
				pageView.markFlowPageError(index, err);
				firstError ||= err;
			}
		}));
		if (openSeq !== state.openSeq || !isForegroundDocument(tab)) return;
		if (firstError) showError(firstError, false);
		else setStatus(pageStatus(state.pageIndex, state.doc.pageCount));
		renderMeta(true);
		updateControls();
		for (const shell of state.pageWindow.nodes.values()) pageView.observeFlowPage(shell);
		if (state.thumbnailWindow) {
			for (const [idx, button] of state.thumbnailWindow.nodes) pageView.observeThumbnail(button, idx, openSeq);
		}
		pageView.onViewerScrollSettled(openSeq);
		loadDocumentDetails(openSeq);
	} finally {
		if (deferredRelease) pageView.releasePageResources(state);
		if (ownsLoading && tab.loadingSeq === openSeq) tab.loadingSeq = 0;
		if (openSeq === state.openSeq && isForegroundDocument(tab)) setBusy(false);
	}
}

async function refreshPendingFonts() {
	const tab = documentTab(), state = tab.state;
	if (!state.fontRenderPending || !state.ready || document.body.hasAttribute("data-busy") || hasPendingCanvasEdit(tab)) return;
	await refreshFontPreview(false, tab);
}

async function toggleAnnotations() {
	if (document.body.hasAttribute("data-busy")) {
		return;
	}
	const tab = documentTab(), state = tab.state;
	if (hasPendingCanvasEdit() && !await commitPendingEdit(tab)) return;
	if (!isForegroundDocument(tab) || document.body.hasAttribute("data-busy")) return;
	const previous = state.renderAnnotations;
	state.renderAnnotations = !state.renderAnnotations;
	updateAnnotationButton();
	if (!state.doc) {
		return;
	}
	try {
		await refreshPageDisplay();
	} catch (err) {
		state.renderAnnotations = previous;
		if (isForegroundDocument(tab)) {
			updateAnnotationButton();
			showError(err, false);
		}
	}
}

function updateDisplayControls() {
	const disabled = !state.ready || !state.doc || state.exporting || document.body.hasAttribute("data-busy");
	el.renderVectorButton.disabled = el.renderRasterButton.disabled = disabled || state.editing;
	el.renderVectorButton.setAttribute("data-pressed", String(pageView.displayMode() === "svg"));
	el.renderRasterButton.setAttribute("data-pressed", String(pageView.displayMode() === "raster"));
	updateDPIControl();
}

async function refreshPageDisplay(anchor = pageView.scaleAnchor(0), openSeq) {
	const selection = state.editing ? { index: canvasEditor.selected?.index ?? state.pageIndex, ids: canvasEditor.items().map(item => item.id).filter(id => typeof id === "string") } : null;
	await openDocument({
		pageIndex: state.pageIndex, fitMode: state.fitMode, scale: state.scale,
		skipAutoFonts: true, reuseSession: true, keepPreview: true, keepSearch: true,
		previewAnchor: anchor, selection, openSeq, throwError: true,
	});
}

async function changeDisplayMode(mode = state.renderMode) {
	const tab = documentTab(), state = tab.state;
	if (document.body.hasAttribute("data-busy")) {
		el.imageDPI.value = String(state.renderDPI);
		updateDPIControl();
		return;
	}
	if (hasPendingCanvasEdit() && !await commitPendingEdit(tab)) {
		if (isForegroundDocument(tab)) {
			el.imageDPI.value = String(state.renderDPI);
			updateDPIControl();
		}
		return;
	}
	if (!isForegroundDocument(tab) || document.body.hasAttribute("data-busy")) return;
	if (state.editing) mode = state.renderMode;
	const dpi = currentImageDPI();
	if (state.renderDPI === dpi && state.renderMode === mode) return;
	const previous = { dpi: state.renderDPI, mode: state.renderMode };
	state.renderDPI = dpi;
	state.renderMode = mode;
	updateDisplayControls();
	if (!state.doc || state.editing || (previous.mode === mode && mode === "svg")) return;
	const anchor = pageView.scaleAnchor(0);
	const wasmSeq = state.wasmSeq;
	try {
		await refreshPageDisplay(anchor);
	} catch (err) {
		if (tab.closed || tab.state !== state || wasmSeq !== state.wasmSeq) return;
		state.renderDPI = previous.dpi;
		state.renderMode = previous.mode;
		if (isForegroundDocument(tab)) {
			el.imageDPI.value = String(previous.dpi);
			updateDisplayControls();
			await refreshPageDisplay(anchor).catch(() => {});
			if (isForegroundDocument(tab)) {
				updateDisplayControls();
				showError(err, false);
			}
		} else {
			clearTabPageCaches(state);
			tab.refreshPending = true;
		}
	}
}

async function changeFont(font, changes) {
	const tab = documentTab(), state = tab.state;
	if (tab.fontTask || document.body.hasAttribute("data-busy")) {
		return;
	}
	tab.fontTask = true;
	setBusy(true, "正在更新字体", null, STATUS.fonts, tab);
	try {
		await fontManager.change(font, changes);
		await applyFontChange(tab);
		if (isForegroundDocument(tab) && !state.doc) {
			setStatus(STATUS.ready);
		}
	} catch {
		tab.status = "字体更新失败";
		if (isForegroundDocument(tab)) { renderFontList(); setStatus(tab.status); }
	} finally {
		tab.fontTask = false;
		setBusy(false, "", 0, "", tab);
	}
}

function renderFontList() {
	refreshEditorFonts();
	if (state.ready && state.editing) loadEditorFonts(false);
	el.fontList.replaceChildren();
	const fonts = fontManager.records();
	if (!fonts.length) {
		const empty = document.createElement("div");
		empty.className = "font-empty";
		empty.textContent = "暂无字体";
		el.fontList.append(empty);
		return;
	}
	const fragment = document.createDocumentFragment();
	for (const font of fonts) {
		const row = document.createElement("div");
		row.className = "font-row";
		row.dataset.fontId = font.id;
		const source = document.createElement("span");
		source.className = "font-source";
		source.textContent = fontSourceText(font.source);
		const enabled = document.createElement("input");
		enabled.type = "checkbox";
		enabled.checked = font.enabled;
		const enabledText = document.createElement("span");
		enabledText.textContent = font.enabled ? "启用" : "停用";
		enabled.addEventListener("change", async () => {
			await changeFont(font, { enabled: enabled.checked });
		});
		const name = document.createElement("input");
		name.className = "font-name-input";
		name.value = font.name;
		name.addEventListener("change", async () => {
			const next = name.value.trim();
			if (!next) {
				name.value = font.name;
				return;
			}
			await changeFont(font, { name: next });
		});
		const main = document.createElement("div");
		main.className = "font-main";
		main.append(source, name);
		const toggle = document.createElement("label");
		toggle.className = "font-toggle";
		toggle.append(enabled, enabledText);
		const remove = document.createElement("button");
		remove.className = "icon-button remove-button font-delete";
		remove.type = "button";
		remove.title = "删除字体";
		remove.addEventListener("click", async () => {
			await changeFont(font);
		});
		const actions = document.createElement("div");
		actions.className = "font-actions";
		actions.append(toggle, remove);
		row.append(main, actions);
		fragment.append(row);
	}
	el.fontList.append(fragment);
}

function fontSourceText(source) {
	switch (source) {
	case "browser":
		return "系统";
	default:
		return "上传";
	}
}

function updateLocalFontButton() {
	const supported = fontManager.canReadLocal();
	el.localFontButton.disabled = !supported;
	updateFontPermissionHint();
}

function updateFontPermissionHint() {
	el.fontPermissionHint.hidden = !fontManager.canReadLocal() || fontManager.permission === "granted";
}

function clearSecurityForms() {
	finishResourcePick(false);
	if (sealPreview) finishSealPosition(false);
	finishCredentials(null);
	clearEncryptionForm();
	el.encryptionPanel.close();
	el.signKey.value = "";
	el.signKeyPassword.value = "";
	if (el.signPanel.open) el.signPanel.close();
	if (el.verifyPanel.open) el.verifyPanel.close();
}

function updateCredentialsType() {
	const certificate = el.credentialsType.value === "certificate";
	el.credentialsStatus.textContent = "";
	el.credentialsPasswordRow.hidden = certificate;
	el.credentialsCertificateRow.hidden = el.credentialsKeyRow.hidden = !certificate;
	el.credentialsKeyPasswordRow.hidden = !certificate;
	el.credentialsPassword.required = !certificate;
	el.credentialsCertificate.required = el.credentialsKey.required = certificate;
	el.credentialsPassword.value = "";
	releaseFormFiles(el.credentialsForm);
	el.credentialsCertificate.value = el.credentialsKey.value = "";
	el.credentialsKeyPassword.value = "";
}

function notifyCredentialsAvailable() {
	for (const resolve of credentialWaiters.splice(0)) resolve();
}

function finishCredentials(credentials) {
	const request = credentialRequest;
	if (!request) return;
	if (request.batch) batch.credentialType = el.credentialsType.value;
	else if (request.tab) request.tab.credentialType = el.credentialsType.value;
	credentialRequest = null;
	if (request.batch) {
		if (workspace.batchCredentials === request) workspace.batchCredentials = null;
	} else if (request.tab && request.tab.credentials === request) {
		request.tab.credentials = null;
	}
	el.credentialsPassword.value = "";
	el.credentialsUser.value = "";
	releaseFormFiles(el.credentialsForm);
	el.credentialsCertificate.value = el.credentialsKey.value = "";
	el.credentialsKeyPassword.value = "";
	el.credentialsFile.textContent = "";
	el.credentialsFile.title = "";
	el.credentialsFileRow.hidden = true;
	const wasOpen = el.credentialsPanel.open;
	if (wasOpen) el.credentialsPanel.close();
	const complete = () => {
		const valid = request.batch ? !batch.canceled : !request.tab?.closed && (!request.tab?.opening || !request.tab.opening.controller.signal.aborted) && (request.tab?.opening || request.openSeq === state.openSeq || request.tab === workspace.active);
		if (valid) request.resolve(credentials);
		else {
			credentials?.password?.fill(0);
			credentials?.key?.fill(0);
			credentials?.keyPassword?.fill(0);
			request.resolve(null);
		}
		if (!credentialRequest && !workspace.batchCredentials) credentialRequest = documentTab().credentials || null;
		notifyCredentialsAvailable();
	};
	if (wasOpen && request.batch) el.credentialsPanel.addEventListener("close", complete, { once: true });
	else complete();
}

function prepareCredentialsDialog(request, code, pdf, fileName, type) {
	credentialRequest = request;
	el.credentialsFileRow.hidden = !fileName;
	el.credentialsFile.textContent = fileName;
	el.credentialsFile.title = fileName;
	el.credentialsTypeRow.hidden = pdf;
	el.credentialsUserRow.hidden = pdf;
	el.credentialsType.value = pdf ? "password" : type || "password";
	el.credentialsUser.value = "";
	updateCredentialsType();
	el.credentialsStatus.textContent = code === "invalidCredentials" ? "解锁失败，请重试" : "";
}

async function requestCredentials(code, openSeq, pdf = false, tab = documentTab(), fileName = tab.state?.fileName || "") {
	let resolveRequest;
	const promise = new Promise(resolve => { resolveRequest = resolve; });
	const request = { resolve: resolveRequest, openSeq, tab };
	tab.credentials?.resolve(null);
	tab.credentials = request;
	while (isForegroundDocument(tab) && (workspace.batchCredentials || credentialRequest?.batch)) {
		await new Promise(resolve => credentialWaiters.push(resolve));
		if (tab.closed || tab.credentials !== request) {
			resolveRequest(null);
			return promise;
		}
	}
	const setup = () => {
		prepareCredentialsDialog(request, code, pdf, fileName, tab.credentialType);
		el.progressPanel.hidden = true;
	};
	documentDialogs.openFor(tab, el.credentialsPanel, setup);
	if (isForegroundDocument(tab)) (el.credentialsType.value === "certificate" ? el.credentialsCertificate : el.credentialsPassword).focus();
	return promise;
}

async function requestBatchCredentials(code, pdf = false, fileName = "") {
	while (!batch.canceled) {
		if (workspace.batchCredentials || credentialRequest || el.credentialsPanel.open || documentDialogs.current()?.stack.includes(el.credentialsPanel)) {
			await new Promise(resolve => credentialWaiters.push(resolve));
			continue;
		}
		return new Promise(resolve => {
			const request = { resolve, batch: true };
			workspace.batchCredentials = request;
			prepareCredentialsDialog(request, code, pdf, fileName, batch.credentialType);
			documentDialogs.showApplication(el.credentialsPanel, { allowStacked: true });
			(el.credentialsType.value === "certificate" ? el.credentialsCertificate : el.credentialsPassword).focus();
		});
	}
	return null;
}

async function openWithCredentials(fonts, openSeq, data = state.ofdBytes, importing = false, external = false, tab = documentTab()) {
	const state = tab.state, wasmSeq = state.wasmSeq;
	const callWASM = (name, ...args) => callTabWASM(tab, name, ...args);
	external ||= !importing && Boolean(state.sourceFormat);
	const current = () => !tab.closed && (importing
		? wasmSeq === state.wasmSeq && openSeq === state.importSeq
		: (!tab.opening || !tab.opening.controller.signal.aborted) && (Boolean(tab.opening) || openSeq === state.openSeq));
	const fileName = importing ? data?.name || "" : state.fileName || data?.name || "";
	let credentials = null;
	try {
		while (current()) {
			try {
				if (external) {
					if (fontManager.canReadLocal() && (nativeHost || fontManager.permission === "granted" || fontManager.catalogPromise) && !fontManager.catalogLoaded) {
						await (fontManager.catalogPromise || fontManager.queryLocal()).catch(() => {});
						if (!current()) break;
					}
					state.sourceComplete = false;
					tab.sourceTask = null;
					const result = await callWASM("ofdgoOpenSource", data, fonts, credentials?.password || null, state.renderAnnotations);
					state.savedEncrypted = Boolean(result.encryption?.encrypted);
					state.editorSyncPending = false;
					return result;
				}
				if (importing) return await callWASM("ofdgoLoadImport", data?.nativeFile || data instanceof Blob ? data : new Blob([data]), credentials);
				const result = await callWASM("ofdgoOpen", data, fonts, state.renderAnnotations, credentials, compatibilityPayload());
				state.savedEncrypted = Boolean(result.encryption?.encrypted);
				state.editorSyncPending = false;
				return result;
			} catch (err) {
				if (!current()) break;
				const pdfPassword = err.code === "pdfPassword";
				if (!(external ? pdfPassword : ["credentialsRequired", "invalidCredentials", "pdfPassword"].includes(err.code))) throw err;
				const code = pdfPassword ? credentials ? "invalidCredentials" : "credentialsRequired" : err.code;
				credentials?.password.fill(0);
				credentials?.key?.fill(0);
				credentials?.keyPassword?.fill(0);
				credentials = await requestCredentials(code, openSeq, pdfPassword, tab, fileName);
				if (!credentials || !current()) {
					const canceled = new Error("打开已取消");
					canceled.name = "AbortError";
					throw canceled;
				}
				setProgress(external ? "正在读取文档" : "正在解析文档", null, "", tab);
				if (isForegroundDocument(tab)) el.progressPanel.hidden = false;
			}
		}
		const canceled = new Error("打开已取消");
		canceled.name = "AbortError";
		throw canceled;
	} finally {
		credentials?.password.fill(0);
		credentials?.key?.fill(0);
		credentials?.keyPassword?.fill(0);
	}
}

async function openDocument(options = {}) {
	const tab = documentTab(), state = tab.state;
	const callWASM = (name, ...args) => callTabWASM(tab, name, ...args);
	if (!state.ofdBytes && !state.editorInfo) {
		return;
	}
	const openSeq = options.openSeq || advanceDocumentSequence();
	if (openSeq !== state.openSeq) {
		return;
	}
	const ownsLoading = tab.loadingSeq !== openSeq;
	if (ownsLoading) tab.loadingSeq = openSeq;
	const initialActions = options.activateActions && !state.editing;
	if (openSeq === state.openSeq && isForegroundDocument(tab)) el.pageFrame.style.visibility = "";
	const previewPosition = options.previewScroll && state.pageWindow ? pageView.pageWindowAnchor(state.pageWindow) : null;
	const viewport = options.keepPreview ? el.viewerPanel.getBoundingClientRect() : null;
	const previewIDs = viewport ? [...state.visiblePages].filter((index) => {
		const bounds = pageView.pageShell(index)?.getBoundingClientRect();
		return bounds && bounds.bottom > viewport.top && bounds.top < viewport.bottom;
	}).map((index) => state.doc.pages[index].id) : [];
	const thumbnailPreviews = options.preserveThumbnails ? new Map([...state.pageCache.values()]
		.filter((page) => page.id !== state.doc.pages[state.pageIndex].id).map((page) => [page.id, page])) : null;
	if (!state.ready || state.wasmExited) {
		try {
			await ensureWASM();
		} catch (err) {
			if (ownsLoading && tab.loadingSeq === openSeq) tab.loadingSeq = 0;
			throw err;
		}
	}
	if (openSeq !== state.openSeq) {
		if (ownsLoading && tab.loadingSeq === openSeq) tab.loadingSeq = 0;
		return;
	}
	const resetLocalFonts = !options.skipAutoFonts && !options.keepLocalFonts;
	if (!options.keepSearch) resetSearch();
	else if (!options.keepSearchResults && state.searchQuery) resetSearch(false);
	if (resetLocalFonts) {
		fontManager.localFonts = [];
		updateFontSummary();
		renderFontList();
	}
	const initialDoc = options.doc || null;
	const targetPageHint = Math.min(Math.max(options.pageIndex || 0, 0), Math.max((initialDoc?.pageCount || state.doc?.pageCount || 1) - 1, 0));
	const cachedHintPage = state.pageCache.get(targetPageHint);
	const fastRestore = Boolean(options.restoreTab && !options.keepPreview && options.keepCache && initialDoc && !state.wasmExited && cachedHintPage && (!state.editing || !state.editorInfo || cachedHintPage.hasEditorObjects));
	if (!fastRestore) {
		options.keepPreview ? setBusy(true) : setBusy(true, "正在打开文档", 20, STATUS.opening);
	}
	let details;
	try {
		if (!options.keepPreview && !fastRestore) {
			setProgress("正在解析文档", 52);
		}
		if (openSeq !== state.openSeq) {
			return;
		}
		const fonts = !options.doc && (!options.reuseSession || options.fontsChanged)
			? await fontManager.files(resetLocalFonts ? fontManager.userFonts : fontManager.records()) : null;
		if (openSeq !== state.openSeq) {
			return;
		}
		let doc = options.doc || (options.reuseSession
			? await callWASM("ofdgoConfigure", fonts, state.renderAnnotations)
			: await openWithCredentials(fonts, openSeq));
		if (openSeq !== state.openSeq) {
			return;
		}
		if (options.documentIndex !== undefined && options.documentIndex !== (doc.documentIndex || 0)) {
			doc = await callWASM("ofdgoSelectDocument", options.documentIndex, state.editing);
			if (openSeq !== state.openSeq) return;
		}
		if (options.versionID !== undefined && options.versionID !== (doc.documentVersion || "")) {
			doc = await callWASM("ofdgoSelectVersion", options.versionID);
			if (openSeq !== state.openSeq) return;
		}
		doc = normalizeDocument(doc);
		const pageCount = doc.pageCount || 0;
		const pageIndex = Math.min(Math.max(options.pageIndex || 0, 0), Math.max(pageCount - 1, 0));
		state.doc = doc;
		if (options.resetScroll || !options.skipAutoFonts) {
			state.pageSelection.clear();
			state.pageSelectionAnchor = null;
			state.pageMultiSelect = false;
		}
		state.pageIndex = pageIndex;
		state.scale = options.scale || 1;
		let preferredNavTab = options.preferredNavTab || null;
		if (!options.fitMode) {
			state.rotation = 0;
			const prefs = doc.vPreferences;
			if (prefs && !options.reuseSession && !options.restoreTab) {
				if (prefs.pageLayout === "TwoColumnL" || prefs.pageLayout === "TwoColumnR" || prefs.pageLayout === "TwoPageL" || prefs.pageLayout === "TwoPageR") {
					state.pageLayoutPreference = 2;
				} else if (prefs.pageLayout === "OneColumn" || prefs.pageLayout === "OnePage") {
					state.pageLayoutPreference = 1;
				}
			}
			const defaults = pageView.defaultView(doc.pages?.[pageIndex] || null);
			let continuous = defaults.continuous;
			let fitMode = defaults.fitMode;
			if (prefs && !options.reuseSession && !options.restoreTab) {
				if (prefs.pageLayout === "OneColumn" || prefs.pageLayout === "TwoColumnL" || prefs.pageLayout === "TwoColumnR") continuous = true;
				else if (prefs.pageLayout === "OnePage" || prefs.pageLayout === "TwoPageL" || prefs.pageLayout === "TwoPageR") continuous = false;
				if (options.scale === undefined) {
					if (typeof prefs.zoom === "number" && Number.isFinite(prefs.zoom) && prefs.zoom > 0) {
						fitMode = "free";
						state.scale = Math.min(4, Math.max(0.2, prefs.zoom));
					} else if (prefs.zoomMode === "FitWidth") {
						fitMode = "width";
					} else if (prefs.zoomMode === "FitHeight" || prefs.zoomMode === "FitRect") {
						fitMode = "height";
					}
				}
				if (!COMPACT_LAYOUT.matches && !options.keepPreview) {
					if (prefs.pageMode === "UseOutlines") {
						state.showPages = true;
						preferredNavTab = el.outlinesTab;
					} else if (prefs.pageMode === "UseThumbs") {
						state.showPages = true;
						preferredNavTab = el.pagesTab;
					} else if (prefs.pageMode === "UseAttatchs") {
						state.showMeta = true;
					}
					updateSidebarState();
				}
			}
			pageView.setContinuous(continuous);
			state.fitMode = fitMode;
		} else {
			state.fitMode = options.fitMode;
		}
		const needsAutoFonts = !options.skipAutoFonts
			&& state.doc?.fonts?.some(font => !font.embedded)
			&& fontManager.canReadLocal()
			&& fontManager.permission !== "denied";
		if (needsAutoFonts) {
			if (fontManager.catalogLoaded) {
				if (await autoLoadDocumentLocalFonts(openSeq, tab, Boolean(options.keepLocalFonts))) {
					if (openSeq !== state.openSeq) {
						return;
					}
					await openDocument({
						pageIndex,
						fitMode: state.fitMode,
						scale: state.scale,
						resetScroll: options.resetScroll,
						keepSearch: options.keepSearch,
						restoreTab: options.restoreTab,
						skipAutoFonts: true,
						openSeq,
						reuseSession: true,
						fontsChanged: true,
						activateActions: options.activateActions,
						preferredNavTab,
					});
					return;
				}
			} else {
				tab.pendingAutoFonts = true;
				if (nativeHost || fontManager.permission === "granted") {
					fontManager.queryLocal().catch(() => {});
				}
			}
		}
		if (openSeq !== state.openSeq) {
			return;
		}
		const needsPageSource = !nativeHost && !state.editorInfo && !doc.encryption?.encrypted && Boolean(state.ofdBytes);
		const pageFonts = needsPageSource ? (fonts ?? await fontManager.files(fontManager.records())) : null;
		if (state.editing) scheduleBackgroundTextFont(tab);
		if (openSeq !== state.openSeq) return;
		tab.worker.configurePages?.(needsPageSource ? {
			file: state.ofdBytes, fonts: pageFonts, external: Boolean(state.sourceFormat), fontNames: state.sourceFormat ? [...fontManager.localEntries().keys()] : [], annotations: state.renderAnnotations, document: doc.documentIndex, version: doc.documentVersion, compatibility: compatibilityPayload(), pageLayout: state.pageLayout
		} : null);
		let previewErrors = null;
		if (options.keepPreview) {
			pageView.resetPageLoading();
			clearTabPageCaches(state, { releaseResources: false });
			if (thumbnailPreviews?.size) {
				for (const [id, preview] of thumbnailPreviews) {
					const index = pageIndexByID(doc.pages, id);
					if (index >= 0) state.thumbCache.set(index, { ...preview, previewOnly: true });
				}
			}
			const indices = [...new Set([pageIndex, ...previewIDs.map(id => pageIndexByID(doc.pages, id)).filter(index => index >= 0)])];
			if (options.throwError) {
				await Promise.all(indices.map(index => pageView.loadPageData(index, { openSeq, priority: 0, refresh: true, selection: options.selection })));
			} else {
				await Promise.all(indices.map(index => pageView.loadPageData(index, { openSeq, priority: 0, refresh: true, selection: options.selection }).catch(err => {
					if (openSeq === state.openSeq) {
						previewErrors ??= new Map();
						previewErrors.set(index, err);
					}
				})));
			}
			if (openSeq !== state.openSeq) {
				return;
			}
		}
		if (!options.keepPreview) releaseMediaPlayers(null, tab);
		if (options.clearSelection) options.resetEditor === false ? canvasEditor.clearSelection() : canvasEditor.clear();
		canvasEditor.clearPages(options.resetEditor === false);
		if (options.selection) canvasEditor.pendingSelection = options.selection;
		pageView.resetPageFlow(options.keepPreview || options.keepCache, { keepDetached: Boolean(options.restoreTab && options.keepCache) });
		if (!options.keepPreview && !fastRestore && pageCount > 0) {
			pageView.loadPageData(pageIndex, { openSeq, priority: 0, view: true }).catch(() => {});
			if (state.pageLayout > 1) {
				const pairIdx = pageView.pairPageIndex(pageIndex);
				if (pairIdx >= 0 && pairIdx !== pageIndex && pairIdx < pageCount) {
					pageView.loadPageData(pairIdx, { openSeq, priority: 0, view: true }).catch(() => {});
				}
			}
		}
		if (!options.keepPreview && !fastRestore) {
			const placeholder = document.createElement("div");
			placeholder.className = "page-list-placeholder";
			placeholder.textContent = "正在加载页面";
			el.pageList.replaceChildren(placeholder);
		}
		if (options.resetScroll) {
			el.viewerPanel.scrollLeft = 0;
			el.viewerPanel.scrollTop = 0;
			el.navigationContent.scrollLeft = 0;
			el.navigationContent.scrollTop = 0;
			el.metaPanel.scrollLeft = 0;
			el.metaPanel.scrollTop = 0;
		}
		const hideForOpenAction = initialActions && doc.hasOpenAction === true;
		updateEditorTools();
		pageView.renderPageFlow({ skipSync: true });
		el.pageFrame.style.visibility = hideForOpenAction ? "hidden" : "";
		if (options.previewAnchor) {
			pageView.restoreScaleAnchor(options.previewAnchor);
		} else if (options.restoreAnchor) {
			pageView.restoreScaleAnchor(options.restoreAnchor);
		} else if (options.previewScroll) {
			Object.assign(el.viewerPanel, options.previewScroll);
			if (previewPosition && state.pageWindow) {
				const targetIndex = Math.max(0, Math.min(previewPosition.index, Math.max(pageCount - 1, 0)));
				const targetTop = options.previewScroll.scrollTop <= 0 && pageView.pageRowIndex(state.pageWindow, targetIndex) === 0 && previewPosition.offset <= 0
					? -pageView.windowInset(state.pageWindow)
					: state.pageWindow.offsets[targetIndex] + previewPosition.offset;
				pageView.syncPageWindow(state.pageWindow, targetTop);
			} else if (state.pageWindow) {
				pageView.syncPageWindow(state.pageWindow);
			}
		} else {
			pageView.scrollToPage(pageIndex);
		}
		const pairIdx = state.pageLayout > 1 ? pageView.pairPageIndex(pageIndex) : -1;
		if (options.keepPreview) {
			const primaryPromises = [];
			for (const [index, cachedPage] of state.pageCache) {
				if (cachedPage.previewOnly) continue;
				const queued = pageView.queuePagePresentation(index, cachedPage, openSeq, true);
				if (index === pageIndex || index === pairIdx) primaryPromises.push(queued);
			}
			if (primaryPromises.length) await Promise.all(primaryPromises);
			if (openSeq !== state.openSeq) return;
			if (previewErrors?.size) {
				for (const [index, err] of previewErrors) pageView.markFlowPageError(index, err);
				showError(previewErrors.values().next().value, false);
			}
			pageView.releasePageResources();
		} else if (fastRestore && state.pageWindow) {
			const primaryPromises = [];
			for (const index of state.pageWindow.nodes.keys()) {
				const cachedPage = state.pageCache.get(index);
				if (cachedPage && !cachedPage.previewOnly && (!state.editing || !state.editorInfo || cachedPage.hasEditorObjects) && (state.detachedPages.has(index) || index === pageIndex || index === pairIdx)) {
					const queued = pageView.queuePagePresentation(index, cachedPage, openSeq, true);
					if (index === pageIndex || index === pairIdx) primaryPromises.push(queued);
				}
			}
			if (primaryPromises.length) await Promise.all(primaryPromises);
			if (openSeq !== state.openSeq) return;
		}
		updateControls();
		renderMeta(true);
		if ((options.keepPreview || fastRestore) && !previewErrors?.size) {
			setStatus(pageStatus(pageIndex, pageCount));
		}
		if (openSeq !== state.openSeq) {
			return;
		}
		const fastMounted = fastRestore && pageView.pageShell(pageIndex)?.classList.contains("rendered")
			&& (pairIdx < 0 || pageView.pageShell(pairIdx)?.classList.contains("rendered"));
		const page = options.keepPreview || fastMounted ? state.pageCache.get(pageIndex)
			: await pageView.renderPage(pageIndex, { keepBusy: !fastRestore, scroll: false, openSeq, fit: false, deferNearby: true, waitPair: state.pageLayout > 1 });
		if (openSeq !== state.openSeq) {
			return;
		}
		if (page && options.activateActions) {
			const hasDocOpenAction = doc.hasOpenAction !== false;
			const hasPageOpenAction = pageView.pageHasOpenAction(state.pageIndex);
			state.openActionEnabled = true;
			state.openActionDocument = !state.editing && hasDocOpenAction;
			state.openActionPage = state.editing || !hasPageOpenAction ? state.doc.pages[state.pageIndex]?.id : null;
			state.openActionTask = null;
			state.openActionPending = null;
			if (hideForOpenAction) await activateOpenActions(true);
			else if (state.openActionDocument || hasPageOpenAction) scheduleOpenActions();
		}
		if (openSeq !== state.openSeq || !isForegroundDocument(tab)) return;
		if (page && options.resetScroll) {
			canvasEditor.focus();
		}
		if (options.keepPreview) {
			pageView.renderPageList();
			renderOutlines(false);
			if (preferredNavTab && !preferredNavTab.hidden) showNavigation(preferredNavTab);
			renderMeta(true);
			pageView.queueNearbyPages(state.pageIndex, openSeq);
			loadDocumentDetails(openSeq, details);
		} else {
			if (ownsLoading && tab.loadingSeq === openSeq) tab.loadingSeq = 0;
			el.pageFrame.style.visibility = "";
			setBusy(false, "", 0, "", tab);
			updateControls();
			renderMeta(false);
			if (options.restoreTab || pageView.thumbnailsVisible()) pageView.renderPageList();
			if (options.resetScroll || el.outlineList.childElementCount === 0) {
				renderOutlines(!options.restoreTab);
			}
			if (preferredNavTab && !preferredNavTab.hidden) showNavigation(preferredNavTab);
			const schedulePostOpen = () => {
				if (openSeq !== state.openSeq || !isForegroundDocument(tab)) return;
				pageView.queueNearbyPages(state.pageIndex, openSeq);
				if (!options.restoreTab && !state.thumbnailWindow) pageView.renderPageList();
				if (nativeHost) loadDocumentDetails(openSeq, details);
				else requestAnimationFrame(() => {
					if (openSeq !== state.openSeq || !isForegroundDocument(tab)) return;
					loadDocumentDetails(openSeq, details);
				});
			};
			requestAnimationFrame(schedulePostOpen);
		}
	} catch (err) {
		if (openSeq !== state.openSeq) {
			return;
		}
		if (options.throwError) throw err;
		if (!options.reuseSession && !options.doc) {
			state.ofdBytes = null;
			state.doc = null;
			el.pageList.replaceChildren();
			renderSecurity();
			updateControls();
		}
		showError(err, true);
	} finally {
		if (ownsLoading && tab.loadingSeq === openSeq) tab.loadingSeq = 0;
		if (openSeq === state.openSeq && isForegroundDocument(tab)) el.pageFrame.style.visibility = "";
		if (openSeq === state.openSeq || !isForegroundDocument(tab)) setBusy(false, "", 0, "", tab);
	}
}

function hasHighPriorityPageInFlight(targetState) {
	if (!targetState) return false;
	if (targetState.pagePresentQueue?.size > 0) return true;
	for (const task of targetState.pageInFlight.values()) {
		if (!task.preview && task.priority <= 2) return true;
	}
	return false;
}

function wakeCompleteSource(tab) {
	if (!tab?.sourceWake) return;
	const wake = tab.sourceWake;
	tab.sourceWake = null;
	wake();
}

function waitSourceIdle(tab, delay = 150) {
	return new Promise(resolve => {
		let settled = false;
		const done = () => {
			if (settled) return;
			settled = true;
			clearTimeout(timer);
			if (tab.sourceWake === done) tab.sourceWake = null;
			resolve();
		};
		tab.sourceWake = done;
		const timer = setTimeout(done, delay);
	});
}

function completeSource(tab, force = false) {
	const state = tab.state, wasmSeq = state.wasmSeq;
	const hasPending = Boolean(state.doc?.pendingSource);
	if (state.sourceComplete || (!state.sourceFormat && !hasPending) || (state.editorInfo && !hasPending)) return Promise.resolve();
	if (force) {
		tab.sourceForce = true;
		wakeCompleteSource(tab);
	}
	if (tab.sourceTask?.wasmSeq === wasmSeq) return tab.sourceTask.promise;
	const task = { wasmSeq };
	tab.sourceTask = task;
	const current = () => !tab.closed && tab.sourceTask === task && state.wasmSeq === wasmSeq && !state.sourceComplete;
	task.promise = (async () => {
		while (current()) {
			const forced = Boolean(tab.sourceForce);
			if (!forced && (state.viewerFastScroll || state.viewerScrollTimer || hasHighPriorityPageInFlight(state))) {
				await waitSourceIdle(tab, 150);
				continue;
			}
			await new Promise(resolve => setTimeout(resolve, 0));
			if (!current()) break;
			if (!tab.sourceForce && (state.viewerFastScroll || state.viewerScrollTimer || hasHighPriorityPageInFlight(state))) {
				await waitSourceIdle(tab, 150);
				continue;
			}
			let result;
			try {
				result = await callTabWASM(tab, "ofdgoLoadSource", wasmCallOptions({
					priority: 9,
					background: true,
					preload: !tab.sourceForce,
				}));
			} catch (err) {
				if (err?.name === "AbortError" && current() && !state.wasmExited) {
					if ((state.editorInfo && !state.doc?.pendingSource) || state.sourceComplete) {
						tab.sourceTask = null;
						tab.sourceForce = false;
						return;
					}
					if (!tab.sourceForce) await waitSourceIdle(tab, 150);
					continue;
				}
				throw err;
			}
			if (!current()) break;
			if (!result.done) continue;
			state.sourceComplete = true;
			if (state.doc) state.doc.pendingSource = false;
			tab.sourceTask = null;
			tab.sourceForce = false;
			if (nativeHost && state.pendingSourceRelease) {
				const pendingRelease = state.pendingSourceRelease;
				state.pendingSourceRelease = null;
				releaseNative(pendingRelease).catch(() => {});
			}
			state.conversionWarnings = JSON.parse(result.warnings || "null") || [];
			if (!state.editorInfo && result.doc) {
				const normalized = normalizeDocument(result.doc);
				if (normalized && !normalized.pages && state.doc?.pages) delete normalized.pages;
				Object.assign(state.doc, normalized);
				invoiceDocuments.delete(state.doc);
			}
			if (isForegroundDocument(tab)) {
				updateControls();
				loadDocumentDetails(state.openSeq);
			} else tab.pendingAutoFonts = true;
			return;
		}
		if (state.sourceComplete) {
			tab.sourceTask = null;
			tab.sourceForce = false;
			return;
		}
		throw new DOMException("文档已关闭", "AbortError");
	})();
	task.promise.catch(err => {
		if (tab.sourceTask !== task) return;
		tab.sourceTask = null;
		tab.sourceForce = false;
		if (err.name !== "AbortError") {
			tab.status = err.message;
			if (isForegroundDocument(tab)) showError(err, false);
		}
	});
	return task.promise;
}

async function loadDocumentDetails(openSeq, details) {
	const tab = documentTab(), state = tab.state;
	const callWASM = (name, ...args) => callTabWASM(tab, name, ...args);
	if (openSeq !== state.openSeq || !state.doc) return;
	if (!state.sourceComplete && (state.sourceFormat && !state.editorInfo || state.doc.pendingSource)) {
		try {
			const partial = details || await callWASM("ofdgoDocumentInfo", wasmCallOptions({ priority: 7, background: true }));
			if (openSeq !== state.openSeq) return;
			if (partial) {
				const prevOutlines = state.doc.outlines;
				const stillPending = partial.detailsPending !== false;
				Object.assign(state.doc, partial, {
					signaturesChecked: partial.signatureCount !== undefined,
					detailsPending: stillPending,
					detailsError: "",
				});
				if (partial.outlines && (partial.outlines.length !== (prevOutlines?.length || 0) || partial.outlines.length > 0 && JSON.stringify(partial.outlines) !== JSON.stringify(prevOutlines || []))) {
					renderOutlines(false);
				}
				renderMeta();
			}
		} catch (err) {
			if (err?.name !== "AbortError" && openSeq === state.openSeq) {
				showError(err, false);
			}
		}
		if (openSeq === state.openSeq && !state.sourceComplete) completeSource(tab);
		return;
	}
	const isHighPriorityBusy = () => {
		if (state.viewerFastScroll || state.viewerScrollTimer) return true;
		for (const task of state.pageInFlight.values()) {
			if (!task.preview && task.priority <= 2) return true;
		}
		return false;
	};
	try {
		details ||= await callWASM("ofdgoDocumentInfo", wasmCallOptions({ priority: 7, background: true }));
		if (openSeq !== state.openSeq) return;
		Object.assign(state.doc, details, { signaturesChecked: true, detailsPending: false, detailsError: "" });
		renderMeta();
		let firstBatch = true;
		let pollDelay = 16;
		while (openSeq === state.openSeq) {
			if (firstBatch) {
				firstBatch = false;
				if (!nativeHost) await waitForPaint();
			} else {
				const waitMs = !nativeHost && isHighPriorityBusy() ? 60 : pollDelay;
				await new Promise(resolve => setTimeout(resolve, waitMs));
				if (pollDelay < 32) pollDelay = 32;
			}
			if (openSeq !== state.openSeq) return;
			if (!nativeHost && isHighPriorityBusy()) continue;
			const info = await callWASM("ofdgoDocumentInfo", true, wasmCallOptions({ priority: 7, background: true }));
			if (openSeq !== state.openSeq) return;
			if (!info.detailsPending) {
				const needsLocalFonts = info.fonts?.some(font => font.used > 0 && !font.embedded && (font.status === "missing" || font.status === "fallback"));
				Object.assign(state.doc, info, { signaturesChecked: true, detailsPending: false, detailsError: "" });
				renderMeta();
				if (needsLocalFonts && fontManager.canReadLocal() && fontManager.permission !== "denied") {
					if (nativeHost || fontManager.permission === "granted" || fontManager.catalogLoaded || fontManager.catalogPromise) {
						if (!document.body.hasAttribute("data-busy") && !tab.fontTask) {
							await runDocumentAutoLocalFonts(openSeq, tab);
						} else {
							tab.pendingAutoFonts = true;
						}
					} else if (fontManager.permission === "prompt" && !fontManager.catalogLoaded && !tab.error && !state.doc.detailsError && isForegroundDocument(tab) && openSeq === state.openSeq) {
						setStatus("文档含未内嵌字体，可点击系统字体自动匹配");
					}
				}
				return;
			}
		}
	} catch (err) {
		if (openSeq === state.openSeq) {
			Object.assign(state.doc, { detailsPending: false, detailsError: err.message });
			renderMeta();
			showError(err, false);
		}
	}
}

function settingsField(container, label, id, value = "", type = "text", unit = "") {
	const row = document.createElement("label"), title = document.createElement("span");
	row.className = "form-row";
	title.textContent = label;
	const field = document.createElement(type === "textarea" ? "textarea" : "input");
	field.id = `settings${id}`;
	if (type === "textarea") field.rows = 3;
	else field.type = type;
	if (type === "number") field.step = "any";
	if (type === "checkbox") field.checked = Boolean(value);
	else field.value = value ?? "";
	row.append(title, field);
	if (unit) {
		const wrapper = document.createElement("span"), suffix = document.createElement("span");
		wrapper.className = "form-unit";
		suffix.textContent = unit;
		wrapper.append(field, suffix);
		row.append(wrapper);
	}
	container.append(row);
	return field;
}

function revealPanelTab(container) {
	const selected = container.querySelector('[data-selected="true"]');
	if (!selected || !container.clientWidth) return;
	const box = selected.getBoundingClientRect(), viewport = container.getBoundingClientRect();
	if (box.left < viewport.left) container.scrollLeft -= Math.ceil(viewport.left - box.left);
	else if (box.right > viewport.right) container.scrollLeft += Math.ceil(box.right - viewport.right);
}

function renderPanelTabs(container, choices, value, change) {
	const focused = container.contains(document.activeElement) ? document.activeElement.dataset.value : null;
	const left = container.scrollLeft;
	const buttons = choices.map(([key, label, id]) => {
		const button = document.createElement("button");
		button.type = "button";
		button.className = "button";
		button.textContent = label;
		button.dataset.value = key;
		button.setAttribute("data-selected", String(key === value));
		button.tabIndex = key === value ? 0 : -1;
		if (id) button.id = id;
		button.addEventListener("click", async () => {
			const focused = container.contains(document.activeElement);
			await change(key);
			if (focused && container.clientWidth && (document.activeElement === document.body || container.contains(document.activeElement))) container.querySelector(`[data-value="${key}"]`)?.focus({preventScroll: true});
		});
		button.addEventListener("keydown", event => {
			if (event.isComposing || event.altKey || event.ctrlKey || event.metaKey || event.shiftKey) return;
			const index = buttons.indexOf(button);
			const next = event.key === "ArrowRight" ? (index + 1) % buttons.length : event.key === "ArrowLeft" ? (index + buttons.length - 1) % buttons.length : event.key === "Home" ? 0 : event.key === "End" ? buttons.length - 1 : -1;
			if (next < 0 || buttons[next].disabled) return;
			event.preventDefault();
			buttons[next].click();
			container.querySelector(`[data-value="${choices[next][0]}"]`)?.focus({preventScroll: true});
		});
		return button;
	});
	container.replaceChildren(...buttons);
	container.scrollLeft = left;
	if (focused != null) container.querySelector(`[data-value="${focused}"]`)?.focus({preventScroll: true});
	revealPanelTab(container);
}

function renderSettingsTabs() {
	const choices = settings.invoice ? [["basic", "基本", "Basic"], ["items", "明细", "Items"], ["fields", "字段", "Fields"], ["appearance", "票面", "Appearance"], ["xml", "原文", "XML"]].map(([key, label, id]) => [key, label, `settingsInvoiceTab${id}`])
		: SETTINGS_KINDS.filter(([key]) => key !== "actions" || state.editing);
	settingsElements.Tabs.hidden = Boolean(settings.resource) || settings.locked || settings.invoice && !invoiceCurrent();
	if (settingsElements.Tabs.hidden) { settingsElements.Tabs.replaceChildren(); return; }
	renderPanelTabs(settingsElements.Tabs, choices, settings.invoice ? invoicePanel.tab : settings.kind, kind => {
		if (settings.busy) return;
		const body = document.querySelector("#settingsBody");
		if (settings.invoice) {
			if (kind === invoicePanel.tab) return;
			invoicePanel.views.set(JSON.stringify([invoicePanel.key, invoicePanel.tab]), {scroll: body.scrollTop,
				tables: [...body.querySelectorAll(".invoice-table-scroll")].map(node => node.scrollLeft),
				expanded: [...body.querySelectorAll("details")].map(node => node.open)});
			invoicePanel.tab = kind;
			renderDocumentSettings();
			return;
		}
		if (kind === settings.kind) return;
		rememberSettingsDraft();
		settings.views.set(settings.kind, {selected: settings.selected, page: settings.page, scope: settings.scope, object: settings.object, path: [...settings.path], scroll: body.scrollTop,
			expanded: [...settingsElements.Content.querySelectorAll("details")].map(node => node.open)});
		settings.kind = kind;
		const saved = settings.views.get(kind);
		settings.selected = saved?.selected ?? -1;
		if (saved) for (const key of ["page", "scope", "object", "path"]) settings[key] = saved[key];
		settings.view = "";
		return loadDocumentSettings();
	});
}

function settingsSelect(container, label, id, choices, value, change) {
	const row = document.createElement("label"), title = document.createElement("span"), field = document.createElement("select");
	row.className = "form-row";
	title.textContent = label;
	field.id = `settings${id}`;
	const fragment = document.createDocumentFragment();
	for (const [choiceValue, text] of choices) fragment.append(new Option(text, String(choiceValue)));
	field.replaceChildren(fragment);
	if (value != null && choices.some(([key]) => String(key) === String(value))) field.value = String(value);
	if (change) field.addEventListener("change", () => { rememberSettingsDraft(); change(field.value); });
	row.append(title, field);
	container.append(row);
	return field;
}

function settingsButton(label, action, disabled = false, id = "", container = settingsElements.Actions, reason = "") {
	const button = document.createElement("button");
	button.type = "button";
	button.className = "button";
	button.textContent = label;
	button.disabled = disabled;
	if (disabled && reason) button.title = reason;
	if (id) button.id = `settings${id}`;
	button.addEventListener("click", async () => {
		try { await action(); }
		catch (error) { settingsElements.Status.textContent = settings.invoice ? invoiceIssues([error.message]) : error.message; }
	});
	container.append(button);
	return button;
}

function settingsControlRow(field) {
	const row = document.createElement("div"), label = field.closest(".form-row");
	row.className = "settings-control-row";
	label.replaceWith(row);
	row.append(label);
	return row;
}

function settingsSection(label) {
	const section = document.createElement("section"), title = document.createElement("div"), actions = document.createElement("div");
	section.className = "settings-section";
	title.className = "settings-section-title";
	title.textContent = label;
	actions.className = "settings-section-actions";
	section.append(title);
	settingsElements.Content.append(section);
	return {section, actions};
}

function settingsSnapshot() {
	return Object.fromEntries([...settingsElements.Content.querySelectorAll("input,select,textarea")].filter(field => field.id).map(field => [field.id,
		field.type === "checkbox" ? field.checked : field.type === "file" ? [...field.files] : field.multiple ? [...field.selectedOptions].map(option => option.value) : field.value]));
}

function rememberSettingsDraft() {
	if (settings.renderedKind === "invoices") return;
	if (!state.editing || !settings.view || settings.busy) return;
	const values = settingsSnapshot();
	const changed = Object.keys(values).some(id => {
		if (["settingsTemplateReference", "settingsLayerObjects", "settingsTargetPage", "settingsTargetObject"].includes(id)) return false;
		const value = values[id], before = settings.baseline[id];
		return Array.isArray(value) ? value.length !== (before?.length || 0) || value.some((entry, index) => entry !== before?.[index]) : value !== before;
	});
	if (!changed) { settings.drafts.delete(settings.view); return; }
	settings.drafts.set(settings.view, {values, scroll: document.querySelector("#settingsBody")?.scrollTop || 0,
		expanded: [...settingsElements.Content.querySelectorAll("details")].map(node => node.open)});
}

function restoreSettingsDraft() {
	const kind = settings.kind;
	const entry = kind === "bookmarks" ? settings.data.bookmarks?.[settings.selected]?.Name
		: kind === "templates" ? settings.data.page.templates?.[settings.selected]?.ID
		: kind === "layers" ? settings.data.page.layers?.[settings.selected]?.ID : settings.selected;
	settings.view = JSON.stringify([kind, settings.resource?.id || "", kind === "actions" ? [settings.scope, settings.page, settings.object, settings.path] : ["templates", "layers"].includes(kind) ? settings.page : "", entry ?? -1]);
	settings.baseline = settingsSnapshot();
	const draft = settings.drafts.get(settings.view);
	if (!draft) return;
	if (kind === "actions" && draft.values.settingsActionType) {
		renderActionFields(draft.values.settingsActionType, settings.actions[settings.selected] || {});
	}
	for (const [id, value] of Object.entries(draft.values)) {
		const field = document.getElementById(id);
		if (!field || !settingsElements.Content.contains(field)) continue;
		if (field.type === "checkbox") field.checked = value;
		else if (field.type === "file") {
			setInputFiles(field, value);
		} else if (field.multiple) for (const option of field.options) option.selected = value.includes(option.value);
		else if (field.tagName !== "SELECT" || [...field.options].some(option => option.value === value)) field.value = value;
	}
	if (document.querySelector("#settingsDestType")) updateDestinationFields();
	for (const key of ["FillColor", "StrokeColor"]) {
		const field = document.querySelector(`#settings${key}`);
		if (field) field.closest("label").hidden = settingsValue(key + "Mode") !== "solid";
	}
	const zoomField = document.querySelector("#settingsZoom");
	if (zoomField) {
		const custom = settingsValue("ZoomMode") === "Custom";
		zoomField.closest("label").hidden = !custom;
		zoomField.disabled = !custom || !state.editing;
	}
	const body = document.querySelector("#settingsBody");
	for (const [index, node] of [...settingsElements.Content.querySelectorAll("details")].entries()) node.open = draft.expanded?.[index] || false;
	if (body) body.scrollTop = draft.scroll;
}

async function closeDocumentSettings() {
	if (settings.busy) return;
	rememberSettingsDraft();
	if ((settings.drafts.size || [...invoicePanel.drafts.values()].some(draft => draft.dirty.size)) && !await requestConfirmation(settings.invoice ? "发票尚未应用，放弃更改？" : "配置尚未应用，放弃更改？")) return;
	settingsElements.Panel.close();
}

function renderReadonlySettings() {
	for (const field of settingsElements.Content.querySelectorAll("input,select,textarea")) {
		field.disabled = true;
		if (field.id === "settingsTemplateReference") { field.disabled = false; continue; }
		const row = field.closest(".form-row");
		if (!row || row.hidden || field.type === "file") { if (field.type === "file" && row) row.hidden = true; continue; }
		const value = document.createElement("span");
		value.className = "settings-readonly";
		value.textContent = field.tagName === "SELECT" ? field.selectedOptions[0]?.textContent || "—" : field.type === "checkbox" ? field.checked ? "是" : "否" : field.value || field.placeholder || "—";
		field.hidden = true;
		field.after(value);
	}
}

function settingsValue(id) {
	const field = document.querySelector(`#settings${id}`);
	return field?.type === "checkbox" ? field.checked : field?.value ?? "";
}

function isPageGraphicItem(item) {
	return Boolean(item && !item.scoped && !item.items && item.type !== "Annotation" && item.type !== "Signature");
}

async function openDocumentSettings(invoice = false, options = {}) {
	if (!state.doc || !state.ready || state.exporting || document.body.hasAttribute("data-busy")) return;
	if (resourceManager.pick?.settings) { finishResourcePick(); return; }
	invoicePanel.drafts.clear();
	invoicePanel.views.clear();
	invoicePanel.key = "";
	settings.invoice = invoice;
	settingsElements.Title.textContent = invoice ? "电子发票" : "文档配置";
	settingsElements.Panel.classList.toggle("invoice-dialog", invoice);
	settingsElements.Context.replaceChildren();
	settingsElements.Content.replaceChildren();
	settingsElements.Actions.replaceChildren();
	settings.page = options.page ?? state.pageIndex;
	settings.object = options.object ?? (canvasEditor.selected?.index === settings.page && isPageGraphicItem(canvasEditor.selected) ? canvasEditor.selected.id : "");
	settings.path = state.outlineSelection || [];
	settings.selected = -1;
	settings.drafts.clear();
	settings.views.clear();
	settings.view = "";
	settings.resource = null;
	settings.locked = Boolean(options.locked);
	if (options.scope) settings.scope = options.scope;
	if (options.kind) settings.kind = options.kind;
	if (!SETTINGS_KINDS.some(([key]) => key === settings.kind) || settings.kind === "actions" && !state.editing) settings.kind = "bookmarks";
	settingsElements.Tabs.hidden = settings.locked;
	if (settings.locked) settingsElements.Tabs.replaceChildren();
	settingsElements.Panel.showModal();
	await loadDocumentSettings();
}

async function openResourceSettings(kind, id) {
	if (!state.doc || !state.ready || document.body.hasAttribute("data-busy")) return;
	settings.invoice = false;
	settings.resource = {kind, id};
	settings.selected = -1;
	settings.drafts.clear();
	settings.views.clear();
	settings.view = "";
	const page = Number(resourceElements.Page.value);
	settings.page = resourceElements.Page.value !== "" && Number.isInteger(page) && page >= 0 && page < state.doc.pages.length ? page : state.pageIndex;
	settings.object = resourceElements.Object.value || "";
	settings.kind = kind;
	settings.locked = true;
	settingsElements.Panel.showModal();
	await loadDocumentSettings();
}

async function loadDocumentSettings() {
	const tab = documentTab(), state = tab.state, settings = tab.settings;
	const callWASM = (name, ...args) => callTabWASM(tab, name, ...args);
	const sequence = ++settings.sequence, openSeq = state.openSeq;
	const task = settings.loadTask = {};
	const kind = settings.invoice ? "invoices" : settings.kind;
	settings.busy = true;
	renderSettingsTabs();
	settingsElements.Form.inert = true;
	settingsElements.Status.textContent = "正在读取信息";
	settingsElements.Status.title = "";
	try {
		if (kind === "invoices") { await loadInvoiceSettings(sequence, openSeq); return; }
		const needsNav = ["bookmarks", "actions", "extensions"].includes(kind);
		const needsResources = ["actions", "layers", "ColorSpace", "DrawParam"].includes(kind);
		const needsPageSettings = kind === "templates" || kind === "layers";
		const needsStyleResource = (kind === "ColorSpace" || kind === "DrawParam") && Boolean(settings.resource?.id);
		const [navData, resources, pageSettings, styleResource] = await Promise.all([
			needsNav ? callWASM("ofdgoDocumentNavigation", kind) : Promise.resolve({}),
			needsResources ? callWASM("ofdgoDeclaredResources") : Promise.resolve([]),
			needsPageSettings ? callWASM("ofdgoPageSettings", settings.page, kind) : Promise.resolve(null),
			needsStyleResource ? callWASM("ofdgoStyleResource", kind, settings.resource.id) : Promise.resolve(null),
		]);
		if (!isForegroundDocument(tab) || sequence !== settings.sequence || openSeq !== state.openSeq || !settingsElements.Panel.open) return;
		const data = navData || {};
		data.resources = resources || [];
		if (kind === "actions" && state.editing) {
			if (settings.scope === "object") {
				const page = await pageView.loadPageData(settings.page);
				if (!isForegroundDocument(tab) || sequence !== settings.sequence || openSeq !== state.openSeq || !settingsElements.Panel.open) return;
				data.objects = (page.objects || []).filter(isPageGraphicItem);
				if (!data.objects.some(item => item.id === settings.object)) settings.object = data.objects[0]?.id || "";
			}
			if (settings.scope === "outline" && !settings.path.length) settings.path = outlineSettingsChoices()[0]?.[0] ? JSON.parse(outlineSettingsChoices()[0][0]) : [];
			data.actions = (settings.scope === "object" && !settings.object || settings.scope === "outline" && !settings.path.length) ? [] : await callWASM("ofdgoActionList", settings.scope, settings.page, settings.object, settings.path) || [];
		}
		if (needsPageSettings) {
			data.page = pageSettings;
			if (kind === "layers" && state.editing) {
				const page = await pageView.loadPageData(settings.page);
				if (!isForegroundDocument(tab) || sequence !== settings.sequence || openSeq !== state.openSeq || !settingsElements.Panel.open) return;
				data.objects = (page.objects || []).filter(isPageGraphicItem);
			}
		}
		if (kind === "ColorSpace" || kind === "DrawParam") {
			data.resource = needsStyleResource ? (styleResource || {}) : {};
			if (state.editing) {
				const page = await pageView.loadPageData(settings.page);
				if (!isForegroundDocument(tab) || sequence !== settings.sequence || openSeq !== state.openSeq || !settingsElements.Panel.open) return;
				data.objects = (page.objects || []).filter(item => ["TextObject", "PathObject", "CompositeObject"].includes(item.type) && !item.scoped);
			}
		}
		if (!isForegroundDocument(tab) || sequence !== settings.sequence || openSeq !== state.openSeq || !settingsElements.Panel.open) return;
		settings.data = data;
		settings.actions = data.actions || [];
		settingsElements.Status.textContent = "";
		renderDocumentSettings();
	} catch (error) {
		if (isForegroundDocument(tab) && sequence === settings.sequence && openSeq === state.openSeq) {
			settingsElements.Content.replaceChildren();
			settingsElements.Actions.replaceChildren();
			settingsButton("关闭", closeDocumentSettings);
			settingsElements.Status.textContent = error.message;
		}
	} finally {
		if (settings.loadTask === task) {
			delete settings.loadTask;
			settings.busy = false;
			if (isForegroundDocument(tab)) settingsElements.Form.inert = false;
		}
	}
}

function renderDocumentSettings() {
	settingsElements.Context.replaceChildren();
	settingsElements.Content.replaceChildren();
	settingsElements.Actions.replaceChildren();
	const kind = settings.invoice ? "invoices" : settings.kind;
	settings.renderedKind = kind;
	settings.panelScope = state.doc ? documentPanelScope(state) : "";
	const location = document.querySelector("#settingsLocation"), doc = state.doc;
	if (location) {
		const current = doc?.documents?.find(entry => entry.index === doc.documentIndex) || doc?.documents?.[doc?.documentIndex || 0];
		location.textContent = `${current?.title || current?.name || `文档${(doc?.documentIndex || 0) + 1}`}${doc?.documentVersion ? ` · 版本${doc.documentVersion}` : ""}`;
		location.hidden = !(doc?.documents?.length > 1 || doc?.documentVersion);
	}
	settingsElements.Title.textContent = {ColorSpace: "色彩设置", DrawParam: "样式设置", invoices: "电子发票"}[kind] || "文档配置";
	settingsElements.Panel.classList.toggle("invoice-dialog", kind === "invoices");
	renderSettingsTabs();
	if (kind === "invoices") {
		renderInvoiceSettings();
		settingsButton("关闭", closeDocumentSettings, false, "Close").classList.add("settings-close");
		const view = invoicePanel.views.get(JSON.stringify([invoicePanel.key, invoicePanel.tab]));
		const body = document.querySelector("#settingsBody");
		if (view) for (const [index, node] of [...body.querySelectorAll("details")].entries()) node.open = view.expanded[index] || false;
		body.scrollTop = view?.scroll || 0;
		for (const [index, node] of [...body.querySelectorAll(".invoice-table-scroll")].entries()) node.scrollLeft = view?.tables[index] || 0;
		return;
	}
	if (kind === "actions") renderActionSettings();
	else if (kind === "bookmarks") renderBookmarkSettings();
	else if (kind === "permissions") renderPermissionsSettings();
	else if (kind === "vPreferences") renderVPreferencesSettings();
	else if (kind === "extensions") renderExtensionSettings();
	else if (kind === "templates") renderTemplateSettings();
	else if (kind === "layers") renderLayerSettings();
	else if (kind === "ColorSpace" || kind === "DrawParam") renderStyleResourceSettings(kind);
	if (!state.editing) renderReadonlySettings();
	restoreSettingsDraft();
	const move = document.querySelector("#settingsMoveObjects");
	if (move) move.disabled = !document.querySelector("#settingsLayerObjects").selectedOptions.length;
	const target = document.querySelector("#settingsTargetObject");
	if (target) target.dispatchEvent(new Event("change"));
	const lastActions = settingsElements.Content.querySelector(".settings-section:last-child > .settings-section-actions");
	if (lastActions) settingsElements.Actions.append(lastActions);
	settingsButton("关闭", closeDocumentSettings, false, "Close").classList.add("settings-close");
	const draft = settings.drafts.get(settings.view);
	const view = settings.views.get(kind);
	if (!draft && view) for (const [index, node] of [...settingsElements.Content.querySelectorAll("details")].entries()) node.open = view.expanded[index] || false;
	document.querySelector("#settingsBody").scrollTop = draft?.scroll ?? settings.views.get(kind)?.scroll ?? 0;
}

function invoiceSourceKey(source = {}) {
	return JSON.stringify([source.kind || "", source.id || "", source.fileLoc || "", source.nodePath || ""]);
}

function invoiceScope(targetState = state) {
	return {
		documentIndex: targetState.doc.documentIndex || 0,
		version: targetState.doc.documentVersion || "",
		...(targetState.editing ? { revision: targetState.editorInfo.revision } : {})
	};
}

function invoiceCandidates(invoices) {
	const counts = new Map(), result = [];
	for (const invoice of invoices || []) {
		for (const source of new Map((invoice.sources || []).map(value => [invoiceSourceKey(value), value])).values()) {
			const sourceKey = invoiceSourceKey(source);
			const index = counts.get(sourceKey) || 0;
			counts.set(sourceKey, index + 1);
			result.push({ invoice, source, index, key: JSON.stringify([sourceKey, index]) });
		}
	}
	return result;
}

async function loadInvoiceSettings(sequence, openSeq) {
	const tab = documentTab(), state = tab.state, settings = tab.settings, invoicePanel = tab.invoice;
	const callWASM = (name, ...args) => callTabWASM(tab, name, ...args);
	const cached = !state.editing && invoiceDocuments.get(state.doc);
	const data = cached?.openSeq === openSeq && cached.data ? cached.data : await callWASM("ofdgoInvoices");
	if (!isForegroundDocument(tab) || sequence !== settings.sequence || openSeq !== state.openSeq || !settingsElements.Panel.open) return;
	invoicePanel.entries = invoiceCandidates(data.report?.invoices);
	invoicePanel.formats = data.formats || [];
	invoicePanel.issues = (data.report?.issues || []).filter(issue => issue.code !== "missing-data");
	if (!invoicePanel.drafts.has(invoicePanel.key) && !invoicePanel.entries.some(entry => entry.key === invoicePanel.key)) invoicePanel.key = invoicePanel.entries[0]?.key || "";
	const entry = invoicePanel.entries.find(entry => entry.key === invoicePanel.key);
	if (entry && !invoicePanel.drafts.has(entry.key)) {
		const scope = invoiceScope();
		const detail = await callWASM("ofdgoInvoice", JSON.stringify({ source: entry.source, index: entry.index, ...scope }));
		if (!isForegroundDocument(tab) || sequence !== settings.sequence || openSeq !== state.openSeq || !settingsElements.Panel.open) return;
		invoicePanel.drafts.set(entry.key, invoiceDraft(detail, entry, scope));
	}
	settingsElements.Status.textContent = "";
	renderDocumentSettings();
}

function invoiceDraft(detail, entry, scope) {
	return {
		detail, invoice: structuredClone(detail.invoice), entry, scope,
		baselineFields: structuredClone(detail.fields || []),
		dirty: new Set(), changes: new Map(),
		addedItems: new Set(),
		bindings: structuredClone(detail.bindings || []), xml: detail.xml || "", page: state.pageIndex, object: "", field: "",
		layout: { font: "", fontSize: 4, pageWidth: 210, pageHeight: 297, margin: 15 }, synchronize: !!detail.bindings?.length && !!detail.capabilities?.sync,
		options: { name: "", encoding: { schemaRef: "", context: {}, units: [] } },
		fragments: {}, item: 0
	};
}

function invoiceCurrent() {
	return invoicePanel.drafts.get(invoicePanel.key);
}

function invoiceDirty(draft, section) {
	draft.dirty.add(section);
	const button = document.querySelector("#settingsInvoiceApply");
	if (button) button.disabled = !state.editing;
	const reset = document.querySelector("#settingsInvoiceReset");
	if (reset) reset.disabled = !state.editing;
}

function invoiceInput(container, label, id, value, change, disabled = false, type = "text", unit = "") {
	const field = settingsField(container, label, `Invoice${id}`, value, type, unit);
	field.disabled = disabled;
	field.addEventListener("input", () => change(type === "checkbox" ? field.checked : field.value));
	if (!state.editing && type !== "textarea") {
		const text = document.createElement("span");
		text.className = "settings-readonly";
		text.id = field.id;
		text.textContent = type === "checkbox" ? value ? "是" : "否" : value || "-";
		field.replaceWith(text);
		return text;
	}
	if (!state.editing && type === "textarea") {
		field.disabled = false;
		field.readOnly = true;
	}
	return field;
}

function invoiceValue(invoice, field, item = -1) {
	const keys = field.split(".");
	let value = keys[0] === "items" ? invoice.items?.[item] : invoice;
	if (keys[0] === "items") keys.shift();
	for (const key of keys) value = value?.[key];
	return value ?? "";
}

function invoiceSetValue(invoice, field, item, value) {
	const keys = field.split(".");
	let target = keys[0] === "items" ? invoice.items[item] : invoice;
	if (keys[0] === "items") keys.shift();
	for (const key of keys.slice(0, -1)) target = target[key] ||= {};
	target[keys.at(-1)] = value;
}

function invoiceIssues(issues, details = false) {
	const codes = {
		"appearance-not-synchronized": "票面未同步",
		"signature-review-required": "需重新验签"
	};
	const messages = {
		"unsupported invoice XML root or version": "暂不支持此发票格式或版本",
		"unsupported eInvoice namespace or version": "暂不支持此发票格式或版本",
		"unsupported EInvoice version": "暂不支持此发票版本",
		"EInvoice requires a unique versioned Header": "发票头信息不完整",
		"invoice text exceeds original reference slot capacity": "原框空间不足，请缩短文字",
		"invoice slot requires Font or FontData with the missing characters:": "字体缺字，请更换字体",
		"invoice references cross columns or reverse reading order": "图元跨列，无法重排",
		"invoice references do not form adjacent aligned text rows": "图元未对齐，无法重排"
	};
	return [...new Set((issues || []).map(issue => {
		const message = typeof issue === "string" ? issue : issue.message || issue.code;
		const translated = messages[message] || Object.entries(messages).find(([prefix]) => prefix.endsWith(":") && message?.startsWith(prefix))?.[1] || message;
		if (typeof issue === "string") return details ? message : translated;
		if (details) return [issue.source?.fileLoc || issue.source?.id || issue.source?.kind, issue.source?.nodePath, issue.field, message].filter(Boolean).join("：");
		return [issue.field, codes[issue.code] || translated].filter(Boolean).join("：");
	}).filter(Boolean))].join("\n");
}

function renderInvoiceSettings() {
	const tab = documentTab(), state = tab.state, invoicePanel = tab.invoice;
	const context = settingsElements.Context, content = settingsElements.Content;
	settingsElements.Status.title = "";
	const draft = invoiceCurrent();
	const sources = [...new Map(invoicePanel.entries.map(entry => [invoiceSourceKey(entry.source), entry.source])).entries()];
	if (sources.length) settingsSelect(context, "来源", "InvoiceSource", sources.map(([key, source]) => [key, source.fileLoc || source.id || source.kind]), draft?.entry ? invoiceSourceKey(draft.entry.source) : null, value => {
		invoicePanel.key = invoicePanel.entries.find(entry => invoiceSourceKey(entry.source) === value).key;
		loadDocumentSettings();
	});
	const candidates = invoicePanel.entries.filter(entry => !draft?.entry || invoiceSourceKey(entry.source) === invoiceSourceKey(draft.entry.source));
	const choices = candidates.map(entry => [entry.key, entry.invoice.number || entry.invoice.code || `${entry.invoice.kind} · ${entry.index + 1}`]);
	if (invoicePanel.drafts.has("new")) choices.push(["new", "新建"]);
	if (choices.length) settingsSelect(context, "发票", "InvoiceEntry", choices, invoicePanel.key, value => { invoicePanel.key = value; loadDocumentSettings(); });
	if (state.editing) {
		const actions = document.createElement("div");
		actions.className = "invoice-actions";
		context.append(actions);
		settingsButton("新建", newInvoiceDraft, false, "InvoiceNew", actions);
		settingsButton("导入", () => readInvoiceFile(async text => {
			const value = await newInvoiceDraft();
			if (!value || !isForegroundDocument(tab)) return;
			value.xml = text;
			value.importing = true;
			value.dirty.add("xml");
			invoicePanel.tab = "xml";
			renderDocumentSettings();
		}), false, "InvoiceImport", actions);
	}
	if (!draft) {
		settingsElements.Status.textContent = invoiceIssues(invoicePanel.issues) || "暂无发票";
		settingsElements.Status.title = invoiceIssues(invoicePanel.issues, true);
		return;
	}
	const body = document.createElement("div");
	body.id = "invoiceTabContent";
	content.append(body);
	if (invoicePanel.tab === "basic") renderInvoiceBasic(body, draft);
	else if (invoicePanel.tab === "items") renderInvoiceItems(body, draft);
	else if (invoicePanel.tab === "fields") renderInvoiceFields(body, draft);
	else if (invoicePanel.tab === "appearance") renderInvoiceAppearance(body, draft);
	else renderInvoiceXML(body, draft);
	settingsButton("校验", () => validateInvoiceDraft(draft), false, "InvoiceValidate");
	settingsButton("导出", () => downloadBytes(new TextEncoder().encode(JSON.stringify(draft.invoice, null, 2)), "application/json", "invoice.json"), false, "InvoiceExportJSON");
	if (state.editing) {
		settingsButton("应用", () => applyInvoiceDraft(draft), !draft.dirty.size, "InvoiceApply");
		if (draft.entry) settingsButton("同步", async () => {
			if (!draft.detail.capabilities?.sync || draft.dirty.has("bindings")) {
				invoicePanel.tab = "appearance";
				draft.status = draft.dirty.has("bindings") ? "请先应用票面绑定" : draft.bindings.length ? draft.detail.capabilities?.reasons?.sync || "票面关联不可用" : "票面未绑定，请选择字段和图元后绑定";
				renderDocumentSettings();
				return;
			}
			if (draft.dirty.size) {
				await applyInvoiceDraft(draft, true);
				return;
			}
			await commitInvoice(draft, { operation: "sync" });
		}, false, "InvoiceSync");
		settingsButton("还原", () => resetInvoiceDraft(draft), !draft.dirty.size, "InvoiceReset");
		if (draft.entry) settingsButton("删除", async () => {
			if (draft.dirty.size) throw new Error("请先应用或还原草稿");
			if (await requestConfirmation("删除此来源中的发票数据？页面将保留" + invoiceOtherDraftWarning(draft))) await commitInvoice(draft, { operation: "delete" });
		}, !draft.detail.capabilities?.delete, "InvoiceDelete");
	}
	settingsElements.Status.textContent = draft.status || invoiceIssues(draft.detail.issues) || "";
	if (!draft.status) settingsElements.Status.title = invoiceIssues(draft.detail.issues, true);
}

async function newInvoiceDraft() {
	const tab = documentTab(), state = tab.state, settings = tab.settings, invoicePanel = tab.invoice;
	if (!state.editing) return;
	if (invoicePanel.drafts.get("new")?.dirty.size && !await requestConfirmation("放弃尚未应用的新建发票？")) return;
	const format = invoicePanel.formats.find(value => value.create && value.standard !== invoiceReferenceStandard) || invoicePanel.formats.find(value => value.create);
	if (!format) throw new Error("暂无可新建票种");
	const invoice = { kind: format.kind, standard: format.standard, version: format.version, buyer: {}, seller: {}, items: [], facts: [] };
	const scope = invoiceScope();
	const sequence = settings.sequence;
	const detail = await callTabWASM(tab, "ofdgoInvoice", JSON.stringify({ invoice, ...scope }));
	if (!isForegroundDocument(tab) || sequence !== settings.sequence || !settingsElements.Panel.open) return;
	invoicePanel.drafts.set("new", invoiceDraft(detail, null, scope));
	invoicePanel.key = "new";
	invoicePanel.tab = "basic";
	renderDocumentSettings();
	return invoiceCurrent();
}

function renderInvoiceBasic(container, draft) {
	const fields = (draft.detail.fields || []).filter(field => field.item < 0 && !field.field.startsWith("facts.") && !field.field.startsWith("items."));
	const labels = {
		kind: "票种", standard: "规范", version: "版本", number: "号码", code: "代码", date: "日期",
		currency: "币种", status: "状态", amount: "金额", taxAmount: "税额", totalAmount: "合计", remarks: "备注",
		name: "名称", taxId: "税号", address: "地址", phone: "电话", bank: "银行", account: "账号"
	};
	for (const [group, label] of [["basic", "票据"], ["buyer", "购方"], ["seller", "销方"]]) {
		const title = document.createElement("h3"), grid = document.createElement("div");
		title.className = "invoice-group-title";
		title.textContent = label;
		grid.className = "settings-grid";
		container.append(title, grid);
		for (const field of fields.filter(field => field.group === group)) {
			const value = invoiceValue(draft.invoice, field.field);
			const display = field.field === "standard" ? draft.detail.standardLabel || value : value;
			const input = invoiceInput(grid, labels[field.field.split(".").at(-1)] || field.label, `Field_${field.field.replaceAll(".", "_")}`, display, value => {
				invoiceSetValue(draft.invoice, field.field, -1, value);
				invoiceDirty(draft, "model");
			}, !state.editing || !(field.editable || !draft.entry && field.field === "currency" && invoiceIsXBRL(draft.invoice)) || !!draft.entry && !draft.detail.capabilities?.edit);
			if (display !== value) input.title = value;
		}
	}
	if (!draft.entry) renderInvoiceAdvanced(container, draft);
}

function invoiceIsXBRL(invoice) {
	return invoice.standard?.startsWith("http://xbrl.mof.gov.cn/taxonomy/") || false;
}

function renderInvoiceAdvanced(container, draft) {
	const tab = documentTab();
	const details = document.createElement("details"), summary = document.createElement("summary");
	summary.textContent = "高级";
	details.className = "invoice-advanced";
	details.open = draft.advanced || false;
	details.addEventListener("toggle", () => { draft.advanced = details.open; });
	details.append(summary);
	container.append(details);
	const formats = invoicePanel.formats.filter(value => value.create);
	const selected = formats.findIndex(value => value.kind === draft.invoice.kind && value.standard === draft.invoice.standard && value.version === draft.invoice.version);
	settingsSelect(details, "票种", "InvoiceFormat", formats.map((value, index) => [index, `${{ inv: "增值税", einv: "电子票", atr: "航空票", rai: "铁路票" }[value.kind] || value.kind} · ${value.version} · ${value.standard === invoiceReferenceStandard ? "标引" : invoiceIsXBRL(value) ? "XBRL" : "XML"}`]), selected, async value => {
		try {
			const format = formats[Number(value)];
			if (draft.invoice.standard !== format.standard) draft.options.encoding.schemaRef = "";
			Object.assign(draft.invoice, { kind: format.kind, standard: format.standard, version: format.version });
			invoiceDirty(draft, "model");
			await invoiceRefreshFields(draft);
			if (isForegroundDocument(tab) && invoiceCurrent() === draft) renderDocumentSettings();
		} catch (error) {
			if (isForegroundDocument(tab)) settingsElements.Status.textContent = error.message;
		}
	});
	invoiceInput(details, "名称", "Name", draft.options.name, value => { draft.options.name = value; invoiceDirty(draft, "model"); });
	const encoding = draft.options.encoding;
	if (invoiceIsXBRL(draft.invoice)) {
		invoiceInput(details, "模式", "SchemaRef", encoding.schemaRef, value => { encoding.schemaRef = value; invoiceDirty(draft, "model"); });
		for (const [key, label] of [["id", "标识"], ["identifier", "主体"], ["scheme", "方案"], ["instant", "时点"], ["startDate", "起日"], ["endDate", "止日"]]) {
			invoiceInput(details, label, `Context_${key}`, encoding.context[key], value => { encoding.context[key] = value; invoiceDirty(draft, "model"); });
		}
		for (const [index, unit] of encoding.units.entries()) {
			const row = document.createElement("div");
			row.className = "invoice-unit";
			details.append(row);
			for (const [key, label] of [["id", "标识"], ["namespace", "空间"], ["name", "单位"]]) {
				invoiceInput(row, label, `Unit_${index}_${key}`, unit[key], value => { unit[key] = value; invoiceDirty(draft, "model"); });
			}
			settingsButton("删除", () => {
				encoding.units.splice(index, 1);
				invoiceDirty(draft, "model");
				renderDocumentSettings();
			}, false, `InvoiceUnitDelete${index}`, row);
		}
		settingsButton("添加", () => {
			encoding.units.push({ id: "", namespace: "", name: "" });
			invoiceDirty(draft, "model");
			renderDocumentSettings();
		}, false, "InvoiceUnitAdd", details);
	}
	for (const [key, label] of draft.invoice.standard === "EInvoice" ? [["headerXML", "票头"], ["sellerAuthenticationXML", "认证"], ["taxSupervisionXML", "监制"], ["taxBureauSignatureXML", "签名"]] : []) {
		invoiceInput(details, label, `Fragment_${key}`, draft.fragments[key], value => {
			draft.fragments[key] = value;
			invoiceDirty(draft, "model");
		}, false, "textarea");
		settingsButton("导入", () => readInvoiceFile(text => {
			draft.fragments[key] = text;
			invoiceDirty(draft, "model");
			renderDocumentSettings();
		}), false, `InvoiceFragmentImport_${key}`, details);
	}
}

function renderInvoiceItems(container, draft) {
	const tab = documentTab();
	const items = draft.invoice.items ||= [];
	const editable = state.editing && (!draft.entry ? invoicePanel.formats.find(value => value.kind === draft.invoice.kind && value.standard === draft.invoice.standard && value.version === draft.invoice.version)?.items : draft.detail.capabilities?.edit && draft.detail.capabilities?.items);
	draft.item = Math.max(0, Math.min(draft.item, items.length - 1));
	const columns = [["name", "名称"], ["specification", "规格"], ["unit", "单位"], ["quantity", "数量"], ["unitPrice", "单价"], ["amount", "金额"], ["taxRate", "税率"], ["taxAmount", "税额"]];
	const scroll = document.createElement("div"), table = document.createElement("table");
	const head = table.createTHead().insertRow();
	scroll.className = "invoice-table-scroll";
	table.className = "invoice-table";
	table.id = "settingsInvoiceItems";
	for (const label of ["选择", ...columns.map(entry => entry[1])]) {
		const cell = document.createElement("th");
		cell.scope = "col";
		cell.textContent = label;
		head.append(cell);
	}
	const body = table.createTBody();
	for (const [index, item] of items.entries()) {
		const row = body.insertRow(), radio = document.createElement("input");
		radio.type = "radio";
		radio.name = "invoiceItem";
		radio.checked = index === draft.item;
		radio.addEventListener("change", () => {
			draft.item = index;
			renderDocumentSettings();
		});
		row.insertCell().append(radio);
		for (const [key, label] of columns) {
			const input = document.createElement("input");
			input.type = "text";
			input.value = item[key] || "";
			input.id = `settingsInvoiceItem_${index}_${key}`;
			const descriptor = draft.detail.fields?.find(field => field.field === `items.${key}` && field.item === index);
			input.disabled = !editable || !descriptor?.editable;
			input.addEventListener("input", () => {
				item[key] = input.value;
				invoiceDirty(draft, "model");
			});
			const cell = row.insertCell();
			if (!state.editing) {
				const text = document.createElement("span");
				text.className = "settings-readonly";
				text.textContent = item[key] || "-";
				cell.append(text);
			} else cell.append(input);
		}
	}
	scroll.append(table);
	container.append(scroll);
	if (state.editing) {
		const actions = document.createElement("div");
		actions.className = "invoice-actions";
		container.append(actions);
		const reorder = async (direction) => {
			if (draft.changes.size) throw new Error("请先应用原字段修改，再调整明细顺序");
			const next = draft.item + direction;
			[items[next], items[draft.item]] = [items[draft.item], items[next]];
			draft.item = next;
			invoiceDirty(draft, "model");
			await invoiceRefreshFields(draft);
			if (isForegroundDocument(tab) && invoiceCurrent() === draft) renderDocumentSettings();
		};
		settingsButton("添加", async () => {
			const item = {};
			items.push(item);
			draft.addedItems.add(item);
			draft.item = items.length - 1;
			invoiceDirty(draft, "model");
			await invoiceRefreshFields(draft);
			if (isForegroundDocument(tab) && invoiceCurrent() === draft) renderDocumentSettings();
		}, !editable, "InvoiceItemAdd", actions);
		settingsButton("删除", async () => {
			if (draft.changes.size) throw new Error("请先应用原字段修改，再删除明细");
			items.splice(draft.item, 1);
			invoiceDirty(draft, "model");
			await invoiceRefreshFields(draft);
			if (isForegroundDocument(tab) && invoiceCurrent() === draft) renderDocumentSettings();
		}, !editable || !items.length, "InvoiceItemDelete", actions);
		settingsButton("上移", () => reorder(-1), !editable || draft.item === 0 || !items.length, "InvoiceItemUp", actions);
		settingsButton("下移", () => reorder(1), !editable || draft.item >= items.length - 1, "InvoiceItemDown", actions);
	}
}

async function invoiceRefreshFields(draft) {
	const tab = documentTab(), invoicePanel = tab.invoice;
	const invoice = structuredClone(draft.invoice);
	const detail = await callTabWASM(tab, "ofdgoInvoice", JSON.stringify({ invoice, ...draft.scope }));
	if (!tab.closed && [...invoicePanel.drafts.values()].includes(draft) && JSON.stringify(draft.invoice) === JSON.stringify(invoice)) draft.detail.fields = detail.fields;
}

function renderInvoiceFields(container, draft) {
	const facts = (draft.invoice.facts || []).map((fact, index) => ({ fact, field: `facts.${index}`, item: -1 }));
	for (const [item, value] of (draft.invoice.items || []).entries()) {
		for (const [index, fact] of (value.fields || []).entries()) {
			facts.push({ fact, field: `items.fields.${index}`, item });
		}
	}
	const options = facts.map(({ fact, item }, index) => [index, `${item >= 0 ? `明细${item + 1} · ` : ""}${fact.name || "未命名"}${fact.context ? ` · ${fact.context}` : ""} · ${index + 1}`]);
	const owners = [...(!draft.entry && draft.invoice.standard !== invoiceReferenceStandard ? [[-1, "基本"]] : []), ...(draft.invoice.items || []).flatMap((item, index) => !draft.entry || draft.addedItems.has(item) ? [[index, `明细${index + 1}`]] : [])];
	if (state.editing && owners.length) {
		if (!owners.some(([index]) => index === draft.factOwner)) draft.factOwner = owners[0][0];
		settingsSelect(container, "归属", "InvoiceFactOwner", owners, draft.factOwner, value => { draft.factOwner = Number(value); });
		settingsButton("添加", () => {
			const owner = draft.factOwner;
			const target = owner < 0 ? draft.invoice.facts ||= [] : draft.invoice.items[owner].fields ||= [];
			target.push({ name: "", namespace: "", value: "", context: "", unit: "" });
			draft.fact = owner < 0 ? target.length - 1 : (draft.invoice.facts || []).length + draft.invoice.items.slice(0, owner).reduce((sum, item) => sum + (item.fields || []).length, 0) + target.length - 1;
			invoiceDirty(draft, "model");
			renderDocumentSettings();
		}, false, "InvoiceFactAdd", container);
	}
	if (!options.length) return;
	draft.fact = Math.min(draft.fact || 0, facts.length - 1);
	settingsSelect(container, "字段", "InvoiceFact", options, draft.fact, value => {
		draft.fact = Number(value);
		renderDocumentSettings();
	});
	const { fact, field, item } = facts[draft.fact];
	const patchKey = invoiceSourceKey(fact.source);
	const change = draft.changes.get(patchKey);
	const descriptor = draft.detail.fields?.find(value => value.field === field && value.item === item);
	if (descriptor?.bindable) {
		draft.field = JSON.stringify([field, item]);
		const binding = draft.bindings.find(value => value.field === field && value.item === item);
		draft.binding = 0;
		draft.page = binding?.pageIndex ?? state.pageIndex;
		draft.object = binding?.objectId || "";
	}
	const fresh = !draft.entry || item >= 0 && draft.addedItems.has(draft.invoice.items[item]);
	const writable = state.editing && (fresh || descriptor?.editable && !!fact.source?.nodePath);
	for (const [key, label] of [["name", "名称"], ["namespace", "空间"], ["context", "语境"], ["unit", "单位"], ["decimals", "小数"], ["precision", "精度"]]) {
		invoiceInput(container, label, `FactMeta_${key}`, fact[key], value => {
			fact[key] = value;
			invoiceDirty(draft, "model");
		}, !fresh || !state.editing);
	}
	if (fact.source?.nodePath) invoiceInput(container, "路径", "FactPath", fact.source.nodePath, () => {}, true);
	const update = (key, value) => {
		if (fresh) {
			fact[key] = value;
			if (key === "nil" && value) {
				fact.value = "";
				document.querySelector("#settingsInvoiceFactValue").value = "";
			}
			if (key === "value") {
				fact.nil = false;
				document.querySelector("#settingsInvoiceFactNil").checked = false;
			}
			invoiceDirty(draft, "model");
			return;
		}
		const patch = draft.changes.get(patchKey) || {
			source: structuredClone(fact.source), value: fact.value || "", nil: !!fact.nil,
			expectedValue: fact.value || "", expectedNil: !!fact.nil
		};
		patch[key] = value;
		if ((key === "nil" || key === "delete") && value) {
			patch.value = "";
			document.querySelector("#settingsInvoiceFactValue").value = "";
		}
		if (key === "nil" && value) {
			patch.delete = false;
			document.querySelector("#settingsInvoiceFactDelete").checked = false;
		}
		if (key === "delete" && value) {
			patch.nil = false;
			document.querySelector("#settingsInvoiceFactNil").checked = false;
		}
		if (key === "value") {
			patch.nil = false;
			patch.delete = false;
			document.querySelector("#settingsInvoiceFactNil").checked = false;
			document.querySelector("#settingsInvoiceFactDelete").checked = false;
		}
		draft.changes.set(patchKey, patch);
		invoiceDirty(draft, "fields");
	};
	invoiceInput(container, "数值", "FactValue", change?.value ?? fact.value, value => update("value", value), !writable, "textarea");
	if (writable && !fresh && draft.invoice.standard === invoiceReferenceStandard) {
		const fonts = state.doc.fonts || [];
		const libraryFonts = fontManager.editorFonts().filter(font => !font.disabled);
		const font = settingsSelect(container, "字体", "InvoiceFactFont", [["", "原字体"], ...fonts.map(font => [font.id, font.fontName || font.familyName || font.id]), ...libraryFonts.map(font => [`file:${font.id}`, font.fullName || font.name])], change?.font || "", value => update("font", value));
		settingsButton("添加", () => openFontFile(el.fontInput), false, "InvoiceFactAddFont", settingsControlRow(font));
	}
	invoiceInput(container, "空值", "FactNil", change?.nil ?? fact.nil, value => update("nil", value), !writable || draft.invoice.standard === invoiceReferenceStandard, "checkbox");
	if (!fresh) invoiceInput(container, "删除", "FactDelete", change?.delete || false, value => update("delete", value), !writable || draft.invoice.standard === invoiceReferenceStandard, "checkbox");
	else if (state.editing) settingsButton("删除", () => {
		const index = Number(field.split(".").at(-1));
		(item < 0 ? draft.invoice.facts : draft.invoice.items[item].fields).splice(index, 1);
		invoiceDirty(draft, "model");
		renderDocumentSettings();
	}, false, "InvoiceFactDelete", container);
}

function renderInvoiceAppearance(container, draft) {
	const tab = documentTab(), state = tab.state, settings = tab.settings, invoicePanel = tab.invoice;
	const capabilities = draft.detail.capabilities || {};
	const creatingReference = !draft.entry && draft.invoice.standard === invoiceReferenceStandard;
	const writable = state.editing && !!draft.entry;
	const fields = (draft.detail.fields || []).filter(field => field.bindable);
	const choices = fields.map(field => [JSON.stringify([field.field, field.item]), `${field.item >= 0 ? `明细${field.item + 1} · ` : ""}${field.label}`]);
	if (!choices.some(([key]) => key === draft.field)) {
		draft.field = choices[0]?.[0] || "";
		const binding = draft.bindings.find(binding => JSON.stringify([binding.field, binding.item]) === draft.field);
		draft.binding = 0;
		draft.page = binding?.pageIndex ?? state.pageIndex;
		draft.object = binding?.objectId || "";
	}
	settingsSelect(container, "字段", "InvoiceBindingField", choices, draft.field, value => {
		draft.field = value;
		draft.binding = 0;
		const binding = draft.bindings.find(binding => JSON.stringify([binding.field, binding.item]) === value);
		draft.page = binding?.pageIndex ?? state.pageIndex;
		draft.object = binding?.objectId || "";
		renderDocumentSettings();
	});
	const bound = draft.bindings.filter(binding => JSON.stringify([binding.field, binding.item]) === draft.field);
	if (bound.length) {
		draft.binding = Math.min(draft.binding || 0, bound.length - 1);
		settingsSelect(container, "引用", "InvoiceBinding", bound.map((binding, index) => [index, `第${binding.pageIndex + 1}页 · ${binding.objectId}`]), draft.binding, value => {
			draft.binding = Number(value);
			draft.page = bound[draft.binding].pageIndex;
			draft.object = bound[draft.binding].objectId;
			renderDocumentSettings();
		});
	}
	settingsPages(container, "InvoicePage", draft.page, value => {
		draft.page = Number(value);
		draft.object = "";
		renderDocumentSettings();
	});
	const object = settingsSelect(container, "图元", "InvoiceObject", [[draft.object, draft.object || "选择"]], draft.object, value => {
		draft.object = value;
		renderDocumentSettings();
	});
	object.disabled = !writable || !capabilities.bind;
	const actions = document.createElement("div");
	actions.className = "invoice-actions";
	container.append(actions);
	settingsButton("定位", async () => {
		if (!draft.object) return;
		settings.page = draft.page;
		await locateSettingsObjects([draft.object]);
	}, !draft.object, "InvoiceLocate", actions);
	if (state.editing) {
		settingsButton("选取", async () => {
			settings.page = draft.page;
			await beginSettingsPick("invoice");
		}, !writable || !capabilities.bind, "InvoicePick", actions, capabilities.reasons?.bind);
		settingsButton("绑定", () => {
			if (!draft.object || !draft.field) throw new Error("请选择字段和图元");
			const [field, item] = JSON.parse(draft.field);
			if (draft.bindings.some(binding => binding.pageIndex === draft.page && binding.objectId === draft.object && (binding.field !== field || binding.item !== item))) throw new Error("此图元已绑定其他字段");
			draft.bindings = draft.bindings.filter(binding => binding.field !== field || binding.item !== item);
			draft.bindings.push({ field, item, pageIndex: draft.page, objectId: draft.object });
			invoiceDirty(draft, "bindings");
			renderDocumentSettings();
		}, !writable || !capabilities.bind || !draft.field, "InvoiceBind", actions, capabilities.reasons?.bind);
		settingsButton("解绑", () => {
			draft.bindings = draft.bindings.filter(binding => !(JSON.stringify([binding.field, binding.item]) === draft.field && binding.pageIndex === draft.page && binding.objectId === draft.object));
			invoiceDirty(draft, "bindings");
			renderDocumentSettings();
		}, !writable || !capabilities.bind || !bound.length, "InvoiceUnbind", actions);
		settingsButton("清空", () => {
			draft.bindings = [];
			invoiceDirty(draft, "bindings");
			renderDocumentSettings();
		}, !writable || !capabilities.bind || !draft.bindings.length, "InvoiceUnbindAll", actions);
	}
	if (writable || state.editing && creatingReference) {
		const details = document.createElement("details"), summary = document.createElement("summary");
		summary.textContent = "生成";
		details.className = "invoice-advanced";
		details.append(summary);
		container.append(details);
		details.open = draft.layoutOpen || false;
		details.addEventListener("toggle", () => { draft.layoutOpen = details.open; });
		const fonts = state.doc.fonts || [];
		const libraryFonts = fontManager.editorFonts().filter(font => !font.disabled);
		const font = settingsSelect(details, "字体", "InvoiceFont", [["", "选择"], ...fonts.map(font => [font.id, font.fontName || font.familyName || font.id]), ...libraryFonts.map(font => [`file:${font.id}`, font.fullName || font.name])], draft.fontChoice || draft.layout.font, value => {
			draft.fontChoice = value;
			draft.layout.font = value.startsWith("file:") ? "" : value;
			if (creatingReference) invoiceDirty(draft, "model");
			renderDocumentSettings();
		});
		const fontRow = settingsControlRow(font);
		settingsButton("添加", () => openFontFile(el.fontInput), false, "InvoiceAddFont", fontRow);
		settingsButton("嵌入", async () => {
			const font = fonts.find(value => value.id === draft.layout.font);
			if (!font) throw new Error("请选择字体");
			const before = invoiceScope(tab.state);
			const refresh = () => {
				if (tab.closed || !tab.state.doc || !tab.state.editorInfo) return;
				const next = invoiceScope(tab.state);
				if (next.documentIndex !== before.documentIndex || next.version !== before.version) return;
				for (const value of tab.invoice.drafts.values()) {
					if (value.scope.documentIndex === before.documentIndex && value.scope.version === before.version && value.scope.revision === before.revision) {
						value.scope.revision = next.revision;
					}
				}
				if (isForegroundDocument(tab) && settingsElements.Panel.open && tab.settings.invoice) renderDocumentSettings();
			};
			await openFontBinding(font);
			if (tab.closed) return;
			if (isForegroundDocument(tab) && fontBindingElements.Panel.open || documentDialogs.current(tab)?.stack.includes(fontBindingElements.Panel)) {
				documentDialogs.request(fontBindingElements.Panel, tab).then(refresh);
			} else {
				refresh();
			}
		}, !draft.layout.font || !!fonts.find(font => font.id === draft.layout.font)?.embedded, "InvoiceEmbedFont", fontRow);
		for (const [key, label] of [["fontSize", "字号"], ["pageWidth", "页宽"], ["pageHeight", "页高"], ["margin", "边距"]]) {
			const input = invoiceInput(details, label, `Layout_${key}`, draft.layout[key], value => { draft.layout[key] = Number(value); if (creatingReference) invoiceDirty(draft, "model"); }, false, "number", "mm");
			input.min = key === "margin" ? "0" : "0.01";
		}
		settingsButton("生成", async () => {
			if (draft.dirty.size) throw new Error("请先应用草稿");
			if (!draft.layout.font && !draft.fontChoice?.startsWith("file:")) throw new Error("请选择字体");
			const openSeq = state.openSeq, sequence = settings.sequence;
			const fontChoice = draft.fontChoice, layout = structuredClone(draft.layout);
			let fontData;
			if (fontChoice?.startsWith("file:")) {
				const font = libraryFonts.find(value => `file:${value.id}` === fontChoice);
				if (!font) throw new Error("所选字体不可用");
				fontData = invoiceBase64(await readTextFont(font));
			}
			if (!isForegroundDocument(tab) || openSeq !== state.openSeq || sequence !== settings.sequence || invoiceCurrent() !== draft || !settingsElements.Panel.open || !settings.invoice) return;
			if (draft.dirty.size || draft.fontChoice !== fontChoice || JSON.stringify(draft.layout) !== JSON.stringify(layout)) throw new Error("内容已变更，请重新生成");
			await commitInvoice(draft, { operation: "generate", layout, fontData });
		}, !capabilities.generate, "InvoiceGenerate", details, capabilities.reasons?.generate || (draft.bindings.length ? "请先解除绑定" : ""));
	}
	loadInvoiceObjects(draft).catch(error => { if (isForegroundDocument(tab) && invoiceCurrent() === draft) settingsElements.Status.textContent = error.message; });
}

async function loadInvoiceObjects(draft) {
	const tab = documentTab(), state = tab.state, settings = tab.settings;
	const page = draft.page, sequence = settings.sequence;
	const field = document.querySelector("#settingsInvoiceObject");
	if (!field || !state.doc.pages[page]) return;
	const data = await pageView.loadPageData(page);
	if (!isForegroundDocument(tab) || invoiceCurrent() !== draft || draft.page !== page || sequence !== settings.sequence || !field.isConnected) return;
	const objects = (data.objects || []).filter(item => !item.scoped && item.type === "TextObject");
	const fragment = document.createDocumentFragment();
	fragment.append(new Option("选择", ""));
	for (const item of objects) fragment.append(new Option(`${item.id} · ${(item.text || "文字").slice(0, 60)}`, item.id));
	field.replaceChildren(fragment);
	field.value = draft.object;
}

function invoiceOtherDraftWarning(draft) {
	return [...invoicePanel.drafts.values()].some(value => value !== draft && value.entry && value.dirty.size && invoiceSourceKey(value.entry.source) === invoiceSourceKey(draft.entry.source)) ? "\n该来源其他发票的未应用修改也将放弃" : "";
}

async function resetInvoiceDraft(draft) {
	const section = { xml: "xml", fields: draft.entry ? "fields" : "model", appearance: "bindings" }[invoicePanel.tab] || "model";
	if (!draft.dirty.has(section) || !await requestConfirmation("放弃当前编辑项的未应用修改？")) return;
	if (section === "xml") draft.xml = draft.detail.xml || "";
	else if (section === "fields") draft.changes.clear();
	else if (section === "bindings") draft.bindings = structuredClone(draft.detail.bindings || []);
	else {
		draft.invoice = structuredClone(draft.detail.invoice);
		draft.detail.fields = structuredClone(draft.baselineFields);
		draft.addedItems.clear();
		draft.item = 0;
		draft.fact = 0;
		draft.factOwner = -1;
		draft.options = { name: "", encoding: { schemaRef: "", context: {}, units: [] } };
		draft.fragments = {};
	}
	draft.dirty.delete(section);
	draft.status = "";
	renderDocumentSettings();
}

function renderInvoiceXML(container, draft) {
	const tab = documentTab();
	const writable = state.editing && (!draft.entry || draft.detail.capabilities?.edit);
	invoiceInput(container, "原文", "XML", draft.xml, value => {
		draft.xml = value;
		invoiceDirty(draft, "xml");
	}, !writable, "textarea").rows = 14;
	const actions = document.createElement("div");
	actions.className = "invoice-actions";
	container.append(actions);
	if (state.editing) settingsButton("导入", () => readInvoiceFile(text => {
		draft.xml = text;
		if (!draft.entry) draft.importing = true;
		invoiceDirty(draft, "xml");
		renderDocumentSettings();
	}), !writable, "InvoiceLoadXML", actions);
	settingsButton("导出", async () => {
		const result = await callTabWASM(tab, "ofdgoExportInvoice", JSON.stringify({ ...draft.scope, source: draft.entry.source, index: draft.entry.index }));
		if (!tab.closed) downloadBytes(result.bytes, "application/xml", (draft.entry.source.fileLoc?.split("/").at(-1) || "invoice.xml"));
	}, !draft.entry, "InvoiceExportXML", actions);
}

function readInvoiceFile(accept) {
	const tab = documentTab(), state = tab.state, settings = tab.settings;
	const sequence = settings.sequence, openSeq = state.openSeq;
	const input = document.createElement("input");
	input.type = "file";
	input.accept = ".xml,.xbrl,application/xml,text/xml";
	input.addEventListener("change", async () => {
		const file = input.files[0];
		if (!file) return;
		try {
			const text = new TextDecoder("utf-8", { fatal: true }).decode(await file.arrayBuffer());
			if (!isForegroundDocument(tab) || sequence !== settings.sequence || openSeq !== state.openSeq || !settingsElements.Panel.open) return;
			await accept(text);
		} catch (error) {
			if (isForegroundDocument(tab)) settingsElements.Status.textContent = error.message;
		} finally {
			await releaseNative(file);
		}
	});
	input.click();
}

async function validateInvoiceDraft(draft) {
	const tab = documentTab();
	const request = draft.dirty.size ? buildInvoiceRequest(draft) : { invoice: draft.invoice };
	if (!await prepareInvoiceRequest(draft, request)) return;
	if (!isForegroundDocument(tab)) return;
	const result = await callTabWASM(tab, "ofdgoValidateInvoice", JSON.stringify({ ...draft.scope, source: draft.entry?.source, index: draft.entry?.index, digest: draft.detail.digest, ...request }));
	if (!isForegroundDocument(tab) || invoiceCurrent() !== draft) return;
	const appearance = result.appearance || [];
	const unbound = appearance.some(issue => issue.code === "appearance-unbound");
	const issues = (result.issues || []).filter(issue => issue.code !== "appearance-not-synchronized");
	draft.status = invoiceIssues([...issues, ...appearance.filter(issue => issue.code !== "appearance-unbound")])
		|| (unbound ? "数据校验通过，票面未校验" : draft.entry ? "数据与票面校验通过" : "数据校验通过");
	settingsElements.Status.textContent = draft.status;
}

async function applyInvoiceDraft(draft, synchronize = draft.synchronize) {
	const tab = documentTab(), state = tab.state;
	if (!state.editing || !draft.dirty.size) return;
	const request = buildInvoiceRequest(draft);
	request.synchronize = draft.invoice.standard === invoiceReferenceStandard || synchronize;
	if (!await prepareInvoiceRequest(draft, request)) return;
	if (!isForegroundDocument(tab)) return;
	if (request.operation === "replace" && !await requestConfirmation("替换此来源中的全部发票原文？" + invoiceOtherDraftWarning(draft))) return;
	await commitInvoice(draft, request);
}

async function prepareInvoiceRequest(draft, request) {
	const tab = documentTab(), state = tab.state, settings = tab.settings;
	if (draft.invoice.standard !== invoiceReferenceStandard) return true;
	const creating = request.operation === "create";
	const patches = (request.operation === "batch" ? request.operations : [request]).filter(operation => operation.operation === "patch");
	if (!creating && !patches.length) return true;
	if (creating && !draft.layout.font && !draft.fontChoice?.startsWith("file:")) {
		invoicePanel.tab = "appearance";
		draft.layoutOpen = true;
		renderDocumentSettings();
		throw new Error("请选择标引票面字体");
	}
	const sequence = settings.sequence, openSeq = state.openSeq;
	const doc = state.doc, scope = JSON.stringify(invoiceScope());
	const snapshot = JSON.stringify(request), fontChoice = draft.fontChoice;
	for (const patch of patches) patch.changes = structuredClone(patch.changes);
	const busy = settings.busy;
	settings.busy = true;
	settingsElements.Form.inert = true;
	try {
		if (creating && fontChoice?.startsWith("file:")) {
			const font = fontManager.editorFonts().find(value => `file:${value.id}` === fontChoice && !value.disabled);
			if (!font) throw new Error("所选字体不可用");
			request.fontData = invoiceBase64(await readTextFont(font));
		}
		const fonts = new Map();
		for (const patch of patches) {
			for (const change of patch.changes) {
				if (!change.font?.startsWith("file:")) continue;
				if (!fonts.has(change.font)) {
					const font = fontManager.editorFonts().find(value => `file:${value.id}` === change.font && !value.disabled);
					if (!font) throw new Error("所选字体不可用");
					fonts.set(change.font, invoiceBase64(await readTextFont(font)));
				}
				change.fontData = fonts.get(change.font);
				delete change.font;
			}
		}
		if (!isForegroundDocument(tab) || sequence !== settings.sequence || openSeq !== state.openSeq || doc !== state.doc || scope !== JSON.stringify(invoiceScope()) || invoiceCurrent() !== draft || !settingsElements.Panel.open || !settings.invoice) return false;
		if (draft.fontChoice !== fontChoice || JSON.stringify(buildInvoiceRequest(draft)) !== snapshot) throw new Error("内容已变更，请重新应用");
		return true;
	} finally {
		settings.busy = busy;
		if (isForegroundDocument(tab) && sequence === settings.sequence) settingsElements.Form.inert = busy;
	}
}

function buildInvoiceRequest(draft) {
	if (draft.dirty.has("xml") && draft.dirty.size > 1) throw new Error("原文替换与其他修改冲突，草稿已保留，请先还原其中一项");
	if (draft.dirty.has("model") && draft.dirty.has("fields")) throw new Error("基本、明细与原字段不能同时应用，请先还原一项");
	const section = draft.dirty.has("xml") ? "xml" : "model";
	const request = { synchronize: draft.invoice.standard === invoiceReferenceStandard || draft.synchronize };
	if (section === "xml") {
		Object.assign(request, { operation: draft.entry ? "replace" : "import", xml: draft.xml, options: { name: draft.options.name } });
	} else {
		const options = structuredClone(draft.options);
		if (!invoiceIsXBRL(draft.invoice)) options.encoding = {};
		if (!draft.entry && draft.invoice.standard === invoiceReferenceStandard) {
			delete options.encoding;
			options.layout = structuredClone(draft.layout);
		}
		for (const [key, text] of draft.invoice.standard === "EInvoice" ? Object.entries(draft.fragments) : []) {
			options.encoding[key] = invoiceBase64(new TextEncoder().encode(text));
		}
		if (!draft.entry) Object.assign(request, { operation: "create", invoice: draft.invoice, options });
		else {
			const operations = [];
			if (draft.dirty.has("model")) operations.push({ operation: "set", index: draft.entry.index, invoice: draft.invoice });
			if (draft.dirty.has("fields")) operations.push({ operation: "patch", index: draft.entry.index, changes: structuredClone([...draft.changes.values()]) });
			if (draft.dirty.has("bindings")) operations.push({ operation: "bindings", index: draft.entry.index, bindings: draft.bindings });
			Object.assign(request, operations.length === 1 ? operations[0] : { operation: "batch", operations });
		}
	}
	return request;
}

function invoiceBase64(bytes) {
	let value = "";
	for (let offset = 0; offset < bytes.length; offset += 8192) value += String.fromCharCode(...bytes.subarray(offset, offset + 8192));
	return btoa(value);
}

async function commitInvoice(draft, request) {
	const tab = documentTab(), state = tab.state, settings = tab.settings, invoicePanel = tab.invoice;
	if (!state.editing || settings.busy || document.body.hasAttribute("data-busy")) return;
	if (!settingsElements.Panel.open || !settings.invoice || invoiceCurrent() !== draft) return;
	const scope = invoiceScope();
	if (draft.scope.documentIndex !== scope.documentIndex || draft.scope.version !== scope.version || draft.scope.revision !== scope.revision) throw new Error("文档已变更，请重新打开发票");
	const key = invoicePanel.key;
	const revision = state.editorInfo.revision;
	settings.busy = true;
	settingsElements.Form.inert = true;
	settingsElements.Status.textContent = "正在应用修改";
	try {
		invoicePanel.result = null;
		const changed = await changeDocument("ofdgoChangeInvoice", null, JSON.stringify({ ...draft.scope, source: draft.entry?.source, index: draft.entry?.index || 0, digest: draft.detail.digest, ...request }));
		if (!changed && (tab.closed || state.editorInfo?.revision === revision)) {
			if (isForegroundDocument(tab) && settingsElements.Status.textContent === "正在应用修改") settingsElements.Status.textContent = el.statusText.textContent;
			return;
		}
		const result = invoicePanel.result || state.doc.invoiceResult;
		if (invoicePanel.drafts.get(key) === draft) invoicePanel.drafts.delete(key);
		const currentScope = {documentIndex: state.doc.documentIndex || 0, version: state.doc.documentVersion || "", revision: state.editorInfo.revision};
		for (const [key, value] of invoicePanel.drafts) {
			if (value.scope.documentIndex !== currentScope.documentIndex || value.scope.version !== currentScope.version) continue;
			value.scope.revision = currentScope.revision;
			if (value.entry && draft.entry && invoiceSourceKey(value.entry.source) === invoiceSourceKey(draft.entry.source)) {
				if (!value.dirty.size) invoicePanel.drafts.delete(key);
				else value.status = "同源数据已修改，应用时将检查来源冲突";
			}
		}
		if (request.operation === "delete" || request.operation === "replace") {
			for (const [key, value] of invoicePanel.drafts) {
				if (value.entry && invoiceSourceKey(value.entry.source) === invoiceSourceKey(draft.entry.source)) {
					invoicePanel.drafts.delete(key);
				}
			}
		}
		if (!isForegroundDocument(tab) || !settingsElements.Panel.open || !settings.invoice || invoicePanel.key !== key) return;
		if (result?.source?.kind) invoicePanel.key = JSON.stringify([invoiceSourceKey(result.source), draft.entry?.index || 0]);
		await loadDocumentSettings();
		if (!isForegroundDocument(tab)) return;
		const warning = invoiceIssues(result?.issues).replaceAll("\n", " · ");
		if (warning) {
			const status = "已应用 · " + warning;
			if (invoiceCurrent()) invoiceCurrent().status = status;
			settingsElements.Status.textContent = status;
		}
	} finally {
		settings.busy = false;
		if (isForegroundDocument(tab)) settingsElements.Form.inert = false;
	}
}

function settingsPages(container, id, value, change) {
	return settingsSelect(container, "页码", id, pageSelectChoices(state.doc.pageCount || 0, index => index, value, state.pageIndex), value, change);
}

function outlineSettingsChoices() {
	const result = [];
	const visit = (nodes, path = [], prefix = "") => {
		for (const [index, node] of (nodes || []).entries()) {
			const next = [...path, index], title = prefix + node.title;
			result.push([JSON.stringify(next), title]);
			visit(node.children, next, title + " / ");
		}
	};
	visit(state.doc?.outlines);
	return result;
}

function actionSettingsLabel(action) {
	if (action.Goto) return action.Goto.Bookmark ? `书签 · ${action.Goto.Bookmark.Name}` : `页面 · ${pageIndexByID(state.doc.pages, action.Goto.Dest?.PageID) + 1}`;
	if (action.URI) return `网址 · ${action.URI.URI}`;
	const [key, label, id] = action.Sound ? ["Audio", "音频", action.Sound.ResourceID] : action.Movie ? ["Video", "视频", action.Movie.ResourceID] : ["Attachment", "附件", action.GotoA?.AttachID];
	return `${label} · ${settings.data.resources.find(item => item.kind === key && item.id === referenceIDKey(id))?.name || id || ""}`;
}

function renderActionSettings() {
	const context = settingsElements.Context, content = settingsElements.Content;
	settingsSelect(context, "归属", "Scope", [["document", "文档"], ["page", "页面"], ["object", "图元"], ["outline", "目录"]], settings.scope, value => { settings.scope = value; settings.selected = -1; loadDocumentSettings(); });
	if (settings.scope === "page" || settings.scope === "object") settingsPages(context, "Page", settings.page, value => { settings.page = Number(value); settings.selected = -1; loadDocumentSettings(); });
	if (settings.scope === "object") {
		const objects = settingsSelect(context, "图元", "Object", (settings.data.objects || []).map(item => [item.id, `${item.id} · ${item.text || ({TextObject: "文字", PathObject: "图形", ImageObject: "图片"}[item.type] || "组合")}`]), settings.object, value => { settings.object = value; settings.selected = -1; loadDocumentSettings(); });
		if (!el.objectStylePanel.open) settingsPickControl(objects, "action");
	}
	if (settings.scope === "outline") settingsSelect(context, "目录", "Outline", outlineSettingsChoices(), JSON.stringify(settings.path), value => { settings.path = JSON.parse(value); settings.selected = -1; loadDocumentSettings(); });
	if (el.objectStylePanel.open) for (const field of context.querySelectorAll("select")) field.disabled = true;
	if (settings.selected >= settings.actions.length) settings.selected = -1;
	settingsSelect(context, "动作", "Entry", [[-1, "新增"], ...settings.actions.map((item, index) => [index, `${index + 1} · ${actionSettingsLabel(item)}`])], settings.selected, value => { settings.selected = Number(value); renderDocumentSettings(); });
	const action = settings.actions[settings.selected] || {};
	const type = action.Goto ? action.Goto.Bookmark ? "Bookmark" : "Goto" : ["URI", "GotoA", "Sound", "Movie"].find(key => action[key]) || "Goto";
	settingsSelect(content, "类型", "ActionType", [["Goto", "页面"], ["Bookmark", "书签"], ["URI", "网址"], ["GotoA", "附件"], ["Sound", "音频"], ["Movie", "视频"]], type, value => renderActionFields(value, action));
	const fields = document.createElement("div");
	fields.id = "settingsActionFields";
	content.append(fields);
	renderActionFields(type, action);
	const missing = settings.scope === "object" && !settings.object || settings.scope === "outline" && !settings.path.length;
	settingsButton(settings.selected < 0 ? "添加" : "修改", () => writeActionSettings("save"), missing, "Save");
	settingsButton("删除", () => writeActionSettings("delete"), settings.selected < 0, "Delete");
	settingsButton("上移", () => writeActionSettings("up"), settings.selected <= 0, "Up");
	settingsButton("下移", () => writeActionSettings("down"), settings.selected < 0 || settings.selected >= settings.actions.length - 1, "Down");
}

function renderActionFields(type, action) {
	const fields = document.querySelector("#settingsActionFields");
	fields.replaceChildren();
	if (type === "Goto") renderDestinationFields(fields, action.Goto?.Dest);
	else if (type === "Bookmark") settingsSelect(fields, "书签", "Bookmark", (settings.data.bookmarks || []).map(item => [item.Name, item.Name]), action.Goto?.Bookmark?.Name);
	else if (type === "URI") {
		settingsField(fields, "网址", "URI", action.URI?.URI);
		settingsField(fields, "基址", "Base", action.URI?.Base);
		settingsField(fields, "目标", "Target", action.URI?.Target);
	} else {
		const kind = {GotoA: "Attachment", Sound: "Audio", Movie: "Video"}[type];
		settingsSelect(fields, "资源", "Resource", settings.data.resources.filter(item => item.kind === kind).map(item => [item.id, item.name]), referenceIDKey(action[type]?.ResourceID || action[type]?.AttachID));
		if (type === "GotoA") settingsSelect(fields, "窗口", "NewWindow", [["", "默认"], ["true", "新建"], ["false", "当前"]], action.GotoA?.NewWindow == null ? "" : String(action.GotoA.NewWindow));
		if (type === "Sound") {
			const volume = settingsField(fields, "音量", "Volume", action.Sound?.Volume ?? "", "number");
			volume.min = "0"; volume.max = "100"; volume.step = "1"; volume.placeholder = "默认";
			settingsField(fields, "循环", "Repeat", action.Sound?.Repeat, "checkbox");
			settingsField(fields, "同步", "Synchronous", action.Sound?.Synchronous, "checkbox");
		}
		if (type === "Movie") settingsSelect(fields, "操作", "Operator", [["", "默认"], ["Play", "播放"], ["Stop", "停止"], ["Pause", "暂停"], ["Resume", "继续"]], action.Movie?.Operator || "");
	}
}

function renderDestinationFields(container, dest = {}) {
	const type = dest?.Type || "XYZ";
	settingsSelect(container, "定位", "DestType", [["XYZ", "坐标"], ["Fit", "适页"], ["FitH", "适宽"], ["FitV", "适高"], ["FitR", "区域"]], type, () => updateDestinationFields());
	const index = pageIndexByID(state.doc.pages, dest?.PageID);
	const pages = pageSelectChoices(state.doc.pageCount || 0, idx => pageIDAt(state.doc, idx), index, settings.page, state.pageIndex);
	if (dest?.PageID && index < 0) pages.push([dest.PageID, "页面缺失"]);
	settingsSelect(container, "页码", "DestPage", pages, index >= 0 ? pageIDAt(state.doc, index) : dest?.PageID || pageIDAt(state.doc, settings.page));
	for (const [id, label] of [["Left", "左侧"], ["Top", "顶部"], ["Right", "右侧"], ["Bottom", "底部"], ["Zoom", "缩放"]]) {
		const field = settingsField(container, label, id, dest?.[id] ?? "", "number");
		field.placeholder = id === "Zoom" ? "保持" : "默认";
	}
	updateDestinationFields();
}

function updateDestinationFields() {
	const type = settingsValue("DestType"), required = {XYZ: ["Left", "Top", "Zoom"], Fit: [], FitH: ["Top"], FitV: ["Left"], FitR: ["Left", "Top", "Right", "Bottom"]}[type] || [];
	for (const id of ["Left", "Top", "Right", "Bottom", "Zoom"]) {
		const field = document.querySelector(`#settings${id}`);
		field.closest("label").hidden = !required.includes(id);
		field.disabled = !state.editing || !required.includes(id);
	}
}

function destinationFromSettings() {
	const dest = {Type: settingsValue("DestType"), PageID: settingsValue("DestPage")};
	for (const id of ["Left", "Top", "Right", "Bottom", "Zoom"]) {
		const raw = settingsValue(id);
		dest[id] = raw === "" ? null : Number(raw);
	}
	return dest;
}

function syncStylePanelTarget(tab) {
	const targetState = tab.state, targetSettings = tab.settings;
	if (!isForegroundDocument(tab) || !el.objectStylePanel.open || targetSettings.scope !== "object") return;
	const item = canvasEditor.pageItems(targetSettings.page).find(entry => entry.id === targetSettings.object && isPageGraphicItem(entry));
	const fresh = item || targetSettings.data?.objects?.find(entry => entry.id === targetSettings.object);
	if (item) canvasEditor.select(item);
	if (!fresh) return;
	syncObjectLink(fresh);
	if (targetState.styleTarget?.index === targetSettings.page && targetState.styleTarget.ids.length === 1 && targetState.styleTarget.ids[0] === targetSettings.object) {
		const snapshot = snapshotEditorItem({ ...fresh, index: targetSettings.page });
		targetState.styleTarget = { scope: documentPanelScope(targetState), index: targetSettings.page, ids: [snapshot.id], item: snapshot, items: [snapshot] };
	}
}

async function commitSettings(name, ...args) {
	const tab = documentTab(), state = tab.state, settings = tab.settings;
	if (!state.editing || settings.busy || document.body.hasAttribute("data-busy")) return false;
	rememberSettingsDraft();
	const pending = settings.drafts.get(settings.view), baseline = settings.baseline;
	const revision = state.editorInfo?.revision;
	settings.busy = true;
	settingsElements.Form.inert = true;
	settingsElements.Status.textContent = "正在应用修改";
	const view = settings.view, focus = document.activeElement?.id, body = document.querySelector("#settingsBody"), scroll = body?.scrollTop || 0;
	try {
		const changed = await changeDocument(name, null, ...args);
		if (!changed && (tab.closed || state.editorInfo?.revision === revision)) {
			if (isForegroundDocument(tab) && settingsElements.Status.textContent === "正在应用修改") settingsElements.Status.textContent = el.statusText.textContent;
			return false;
		}
		settings.drafts.delete(view);
		if (pending) {
			const fields = settingsCommittedFields(name, args, Object.keys(pending.values));
			const values = Object.fromEntries(Object.entries(pending.values).filter(([id, value]) => !fields.includes(id) && JSON.stringify(value) !== JSON.stringify(baseline[id])));
			if (Object.keys(values).length) settings.drafts.set(view, {...pending, values});
		}
		if (!isForegroundDocument(tab)) return true;
		await loadDocumentSettings();
		if (!isForegroundDocument(tab)) return true;
		syncStylePanelTarget(tab);
		if (body) body.scrollTop = scroll;
		document.getElementById(focus)?.focus({preventScroll: true});
		return true;
	} finally {
		settings.busy = false;
		if (isForegroundDocument(tab)) settingsElements.Form.inert = false;
	}
}

function settingsCommittedFields(name, args, fields) {
	const binding = ["settingsTargetPage", "settingsTargetObject", "settingsPaintTarget", "settingsPaintMode", "settingsPaintValue"];
	if (name === "ofdgoChangeTemplate") {
		if (args[0] === "update") return ["settingsName", "settingsTemplateOrder"];
		if (args[0] === "replace") return ["settingsSourcePage"];
		if (["bind", "order", "unbind"].includes(args[0])) return ["settingsBindingOrder"];
		if (args[0] === "move") return [];
	}
	if (name === "ofdgoChangeLayer") {
		if (args[0] === "update") return ["settingsLayerType", "settingsDrawParam"];
		if (args[0] === "objects") return ["settingsLayerObjects"];
		if (args[0] === "move") return [];
	}
	if (name === "ofdgoChangeStyleResource") return fields.filter(id => !binding.includes(id));
	if (name === "ofdgoApplyStyleResource") return binding;
	return fields;
}

async function writeActionSettings(operation) {
	const tab = documentTab(), settings = tab.settings;
	if (operation === "save" && !settingsElements.Form.reportValidity()) return;
	rememberSettingsDraft();
	const drafts = new Map(settings.drafts), view = settings.view;
	const actions = structuredClone(settings.actions), index = settings.selected;
	if (operation === "save") {
		const original = actions[index] || {};
		const action = {Event: {document: "DO", page: "PO", object: "CLICK", outline: original.Event || "CLICK"}[settings.scope], Region: original.Region || null};
		const type = settingsValue("ActionType");
		if (type === "Goto") action.Goto = {Dest: destinationFromSettings()};
		else if (type === "Bookmark") action.Goto = {Bookmark: {Name: settingsValue("Bookmark")}};
		else if (type === "URI") action.URI = {URI: settingsValue("URI"), Base: settingsValue("Base"), Target: settingsValue("Target")};
		else if (type === "GotoA") action.GotoA = {AttachID: settingsValue("Resource"), NewWindow: settingsValue("NewWindow") === "" ? null : settingsValue("NewWindow") === "true"};
		else if (type === "Sound") action.Sound = {ResourceID: settingsValue("Resource"), Volume: settingsValue("Volume") === "" ? null : Number(settingsValue("Volume")), Repeat: settingsValue("Repeat"), Synchronous: settingsValue("Synchronous")};
		else action.Movie = {ResourceID: settingsValue("Resource"), Operator: settingsValue("Operator")};
		if (index < 0) { settings.selected = actions.length; actions.push(action); }
		else actions[index] = action;
	} else if (operation === "delete") { actions.splice(index, 1); settings.selected = Math.min(index, actions.length - 1); }
	else {
		const next = index + (operation === "up" ? -1 : 1);
		[actions[index], actions[next]] = [actions[next], actions[index]];
		settings.selected = next;
	}
	if (!await commitSettings("ofdgoChangeActions", settings.scope, settings.page, settings.object, settings.path, JSON.stringify(actions))) { settings.selected = index; return; }
	if (operation !== "save") {
		const context = JSON.parse(view).slice(0, -1), prefix = JSON.stringify(context);
		for (const key of settings.drafts.keys()) if (JSON.stringify(JSON.parse(key).slice(0, -1)) === prefix) settings.drafts.delete(key);
		for (const [key, draft] of drafts) {
			const parts = JSON.parse(key);
			if (JSON.stringify(parts.slice(0, -1)) !== prefix) continue;
			let position = parts.at(-1);
			if (operation === "delete") {
				if (position === index) continue;
				if (position > index) position--;
			} else if (position === index) position = settings.selected;
			else if (position === settings.selected) position = index;
			settings.drafts.set(JSON.stringify([...context, position]), draft);
		}
		if (isForegroundDocument(tab)) renderDocumentSettings();
	}
}

function renderStyleResourceSettings(kind) {
	const properties = settingsSection("属性"), content = properties.section, value = settings.data.resource || {};
	const existing = Boolean(settings.resource.id);
	if (kind === "ColorSpace") {
		settingsSelect(content, "模型", "ColorType", [["RGB", "RGB"], ["GRAY", "GRAY"], ["CMYK", "CMYK"]], value.Type || "RGB");
		settingsSelect(content, "位深", "Bits", [1, 2, 4, 8, 16].map(bits => [bits, String(bits)]), value.BitsPerComponent || 8);
		settingsField(content, "调色板", "Palette", (value.Palette || []).join("\n"), "textarea");
		if (value.Profile) appendInfoLine(content, "配置", value.Profile);
		const file = settingsField(content, "配置文件", "Profile", "", "file");
		file.accept = ".icc,.icm";
		if (value.Profile) settingsField(content, "移除配置", "ClearProfile", false, "checkbox");
	} else {
		settingsSelect(content, "继承", "Relative", [["", "无"], ...settings.data.resources.filter(item => item.kind === "DrawParam" && item.id !== settings.resource.id).map(item => [item.id, item.name])], referenceIDKey(value.Relative));
		const grid = document.createElement("div");
		grid.className = "settings-grid";
		content.append(grid);
		for (const [id, label, unit] of [["LineWidth", "线宽", "mm"], ["MiterLimit", "截断值", ""]]) {
			const field = settingsField(grid, label, id, value[id] || (value[`${id}Set`] ? 0 : ""), "number", unit);
			field.min = "0";
			field.placeholder = "继承";
		}
		settingsSelect(content, "端点", "Cap", [["", "继承"], ["Butt", "平头"], ["Round", "圆头"], ["Square", "方头"]], value.Cap || "");
		settingsSelect(content, "转角", "Join", [["", "继承"], ["Miter", "尖角"], ["Round", "圆角"], ["Bevel", "斜角"]], value.Join || "");
		settingsField(content, "间隔", "DashPattern", value.DashPattern || "");
		settingsField(content, "偏移", "DashOffset", value.DashOffset ?? "", "number", "mm");
		for (const [key, label] of [["FillColor", "填充"], ["StrokeColor", "描边"]]) {
			settingsSelect(content, label, key + "Mode", [["keep", "原有"], ["inherit", "继承"], ["solid", "颜色"]], "keep");
			const field = settingsField(content, label + "颜色", key, "#000000", "color");
			field.closest("label").hidden = true;
			document.querySelector(`#settings${key}Mode`).addEventListener("change", event => { field.closest("label").hidden = event.target.value !== "solid"; });
		}
	}
	content.querySelectorAll("input,select,textarea").forEach(field => { field.disabled = !state.editing; });
	if (!state.editing) return;
	settingsButton(existing ? "修改" : "添加", () => writeStyleResource(kind), false, "Save", properties.actions);
	content.append(properties.actions);
	if (!existing) return;
	const group = settingsSection("绑定"), binding = group.section;
	settingsPages(binding, "TargetPage", settings.page, value => { settings.page = Number(value); loadSettingsObjects(); });
	const objects = settingsSelect(binding, "图元", "TargetObject", [["", "选择"], ...(settings.data.objects || []).map(item => [item.id, `${item.id} · ${item.text || "图元"}`])], settings.object);
	settingsPickControl(objects, "style");
	if (kind === "ColorSpace") {
		settingsSelect(binding, "应用", "PaintTarget", [["fill", "填充"], ["stroke", "描边"]], "fill");
		settingsSelect(binding, "方式", "PaintMode", [["value", "分量"], ["index", "索引"]], "value");
		settingsField(binding, "色值", "PaintValue", value.Type === "CMYK" ? `0 0 0 ${2 ** (value.BitsPerComponent || 8) - 1}` : value.Type === "GRAY" ? "0" : "0 0 0");
	}
	const apply = settingsButton("应用", () => applyStyleResource(kind), !objects.value, "Apply", group.actions);
	const unbind = kind === "DrawParam" ? settingsButton("解绑", () => applyStyleResource(kind, true), !objects.value, "Unbind", group.actions) : null;
	objects.addEventListener("change", () => { apply.disabled = !objects.value; if (unbind) unbind.disabled = !objects.value; });
	binding.append(group.actions);
}

async function loadSettingsObjects() {
	const tab = documentTab(), state = tab.state, settings = tab.settings;
	const sequence = settings.sequence, page = settings.page, openSeq = state.openSeq;
	const field = document.querySelector("#settingsTargetObject");
	field.disabled = true;
	try {
		const data = await pageView.loadPageData(page);
		if (!isForegroundDocument(tab) || sequence !== settings.sequence || page !== settings.page || openSeq !== state.openSeq) return;
		const fragment = document.createDocumentFragment();
		fragment.append(new Option("选择", ""));
		for (const item of data.objects || []) {
			if (["TextObject", "PathObject", "CompositeObject"].includes(item.type) && !item.scoped) {
				fragment.append(new Option(`${item.id} · ${item.text || "图元"}`, item.id));
			}
		}
		field.replaceChildren(fragment);
	} catch (error) { if (isForegroundDocument(tab) && sequence === settings.sequence) settingsElements.Status.textContent = error.message; }
	finally { if (isForegroundDocument(tab) && sequence === settings.sequence) { field.disabled = false; field.dispatchEvent(new Event("change")); } }
}

async function writeStyleResource(kind) {
	const tab = documentTab(), state = tab.state, settings = tab.settings, resourceManager = tab.resources;
	if (!settingsElements.Form.reportValidity()) return;
	const sequence = settings.sequence, openSeq = state.openSeq, resource = settings.resource, open = settingsElements.Panel.open;
	const value = structuredClone(settings.data.resource || {});
	let profile = null;
	const colors = {};
	if (kind === "ColorSpace") {
		value.Type = settingsValue("ColorType");
		value.BitsPerComponent = Number(settingsValue("Bits"));
		value.Palette = settingsValue("Palette").split(/\r?\n/).map(line => line.trim()).filter(Boolean);
		const profileInput = document.querySelector("#settingsProfile");
		const file = profileInput.files[0];
		if (file) {
			try { profile = new Uint8Array(await file.arrayBuffer()); }
			catch (error) { if (isForegroundDocument(tab) && sequence === settings.sequence && openSeq === state.openSeq) settingsElements.Status.textContent = error.message; return; }
			finally { profileInput.value = ""; await releaseNative(file); }
			if (!isForegroundDocument(tab) || sequence !== settings.sequence || openSeq !== state.openSeq || resource !== settings.resource || open !== settingsElements.Panel.open) return;
		}
		else if (settingsValue("ClearProfile")) profile = new Uint8Array();
	} else {
		for (const id of ["Relative", "Cap", "Join", "DashPattern"]) value[id] = settingsValue(id);
		for (const id of ["LineWidth", "MiterLimit"]) value[id] = Number(settingsValue(id));
		value.LineWidthSet = settingsValue("LineWidth") !== "";
		value.MiterLimitSet = settingsValue("MiterLimit") !== "";
		value.DashOffset = settingsValue("DashOffset") === "" ? null : Number(settingsValue("DashOffset"));
		for (const key of ["FillColor", "StrokeColor"]) {
			const mode = settingsValue(key + "Mode");
			if (mode === "inherit") value[key] = null;
			if (mode === "solid") colors[key] = settingsValue(key);
		}
	}
	const before = new Set(settings.data.resources.filter(item => item.kind === kind).map(item => item.id));
	if (await commitSettings("ofdgoChangeStyleResource", kind, settings.resource.id, JSON.stringify(value), profile, JSON.stringify(colors))) {
		if (tab.closed) return;
		if (isForegroundDocument(tab)) await resourceTask(loadManagedResources);
		else await loadManagedResources(tab);
		if (!settings.resource.id) {
			settings.resource.id = resourceManager.items.find(item => item.kind === kind && !before.has(item.id))?.id || "";
			if (isForegroundDocument(tab)) await loadDocumentSettings();
		}
	}
}

async function applyStyleResource(kind, clear = false) {
	const tab = documentTab(), settings = tab.settings;
	const object = settingsValue("TargetObject");
	if (!object) { settingsElements.Status.textContent = "请选择图元"; return; }
	settings.object = object;
	const paint = kind === "ColorSpace" ? {target: settingsValue("PaintTarget"), mode: settingsValue("PaintMode"), value: settingsValue("PaintValue")} : {};
	if (await commitSettings("ofdgoApplyStyleResource", kind, clear ? "" : settings.resource.id, settings.page, object, JSON.stringify(paint)) && !tab.closed) {
		if (isForegroundDocument(tab)) await resourceTask(loadManagedResources);
		else await loadManagedResources(tab);
	}
}

function renderLayerSettings() {
	const tab = documentTab(), settings = tab.settings;
	const entries = settings.data.page.layers || [];
	settingsPages(settingsElements.Context, "Page", settings.page, value => { settings.page = Number(value); settings.selected = -1; loadDocumentSettings(); });
	if (!entries.length && !state.editing) { settingsElements.Status.textContent = "暂无图层"; return; }
	if (settings.selected >= entries.length) settings.selected = -1;
	if (!state.editing && settings.selected < 0 && entries.length) settings.selected = 0;
	const types = {Background: "背景", Body: "正文", Foreground: "前景"};
	const options = entries.map((entry, index) => [index, `${entry.ID} · ${types[entry.Type] || entry.Type} · ${entry.ObjectCount}个图元`]);
	if (state.editing) options.unshift([-1, "新增"]);
	settingsSelect(settingsElements.Context, "图层", "Entry", options, settings.selected, value => { settings.selected = Number(value); renderDocumentSettings(); });
	const entry = entries[settings.selected];
	const properties = settingsSection("属性"), content = properties.section;
	settingsSelect(content, "类型", "LayerType", Object.entries(types), entry?.Type || "Body");
	settingsSelect(content, "样式", "DrawParam", [["", "无"], ...settings.data.resources.filter(item => item.kind === "DrawParam").map(item => [item.id, item.name])], referenceIDKey(entry?.DrawParam));
	content.querySelectorAll("select").forEach(field => { field.disabled = !state.editing; });
	if (state.editing) settingsButton("定位", () => locateSettingsObjects(entry?.ObjectIDs || []), !entry?.ObjectCount, "LocateLayer", properties.actions, "图层没有可定位的图元");
	content.append(properties.actions);
	if (!state.editing) return;
	const write = async (operation, order = 0, objects = []) => {
		const selected = settings.selected;
		if (!entry && operation === "add") settings.selected = entries.length;
		if (!await commitSettings("ofdgoChangeLayer", operation, settings.page, entry?.ID || "", settingsValue("LayerType"), settingsValue("DrawParam"), order, objects)) settings.selected = selected;
	};
	settingsButton(entry ? "修改" : "添加", () => write(entry ? "update" : "add"), false, "Save", properties.actions);
	settingsButton("删除", () => write("delete"), !entry || entry.ObjectCount > 0, "Delete", properties.actions, entry?.ObjectCount ? "图层仍有图元" : "未选择图层");
	settingsButton("上移", () => write("move", entry.Order - 1), !entry || entry.Order === 0, "Up", properties.actions);
	settingsButton("下移", () => write("move", entry.Order + 1), !entry || entry.Order >= entries.filter(item => item.Type === entry.Type).length - 1, "Down", properties.actions);
	if (entry) {
		const binding = settingsSection("图元");
		const objects = settingsSelect(binding.section, "图元", "LayerObjects", (settings.data.objects || []).filter(item => !entry.ObjectIDs?.includes(item.id)).map(item => [item.id, `${item.id} · ${item.text || "图元"}`]), null);
		objects.multiple = true;
		objects.size = Math.min(4, Math.max(2, objects.options.length));
		for (const option of objects.options) option.selected = canvasEditor.items().some(item => item.index === settings.page && item.id === option.value && isPageGraphicItem(item));
		settingsButton("选取", () => beginSettingsPick("layer"), false, "PickLayer", binding.actions);
		const move = settingsButton("移入", () => write("objects", 0, [...objects.selectedOptions].map(option => option.value)), !objects.selectedOptions.length, "MoveObjects", binding.actions);
		objects.addEventListener("change", () => { move.disabled = !objects.selectedOptions.length; });
		binding.section.append(binding.actions);
	}
}

function renderTemplateSettings() {
	const tab = documentTab(), settings = tab.settings;
	const entries = settings.data.page.templates || [], bindings = settings.data.page.bindings || [];
	settingsPages(settingsElements.Context, "Page", settings.page, value => { settings.page = Number(value); loadDocumentSettings(); });
	if (!entries.length && !state.editing) { settingsElements.Status.textContent = "暂无模板"; return; }
	if (settings.selected >= entries.length) settings.selected = -1;
	if (!state.editing && settings.selected < 0 && entries.length) settings.selected = 0;
	const options = entries.map((entry, index) => [index, `${entry.Name || entry.ID}${bindings.some(binding => referenceIDKey(binding.TemplateID) === referenceIDKey(entry.ID)) ? " · 已绑定" : ""}`]);
	if (state.editing) options.unshift([-1, "新增"]);
	settingsSelect(settingsElements.Context, "模板", "Entry", options, settings.selected, value => { settings.selected = Number(value); renderDocumentSettings(); });
	const entry = entries[settings.selected];
	const properties = settingsSection("属性"), content = properties.section;
	settingsField(content, "名称", "Name", entry?.Name);
	settingsSelect(content, "层次", "TemplateOrder", [["Background", "背景"], ["Foreground", "前景"]], entry?.ZOrder || "Background");
	if (entry) appendInfoLine(content, "文件", entry.BaseLoc);
	content.querySelectorAll("input,select").forEach(field => { field.disabled = !state.editing; });
	const bound = entry ? bindings.findIndex(binding => referenceIDKey(binding.TemplateID) === referenceIDKey(entry.ID)) : -1;
	const references = (settings.data.page.templateReferences || []).filter(reference => referenceIDKey(reference.TemplateID) === referenceIDKey(entry?.ID));
	if (references.length) {
		const reference = settingsSelect(content, "引用", "TemplateReference", references.map((ref, index) => [index, `第${ref.PageIndex + 1}页`]), 0);
		settingsButton("定位", () => locateSettingsPage(references[Number(reference.value)].PageIndex), false, "LocateTemplate", properties.actions);
	}
	content.append(properties.actions);
	if (!state.editing) {
		if (bound >= 0) appendInfoLine(content, "绑定层次", {Background: "背景", Foreground: "前景"}[bindings[bound].ZOrder] || "默认");
		return;
	}
	const source = entry ? document.createElement("details") : content;
	if (entry) {
		source.className = "settings-section";
		const title = document.createElement("summary");
		title.textContent = "内容";
		source.append(title);
		settingsElements.Content.append(source);
	}
	settingsPages(source, "SourcePage", settings.page);
	document.querySelector("#settingsSourcePage").closest("label").firstElementChild.textContent = "来源";
	const write = async (operation, order = 0) => {
		if (operation === "replace" && !await requestConfirmation("替换模板内容？当前文档中引用此模板的页面将同步更新。")) return;
		const selected = settings.selected;
		if (operation === "add") settings.selected = entries.length;
		if (!await commitSettings("ofdgoChangeTemplate", operation, ["add", "replace"].includes(operation) ? Number(settingsValue("SourcePage")) : settings.page, entry?.ID || "", settingsValue("Name"), ["bind", "order"].includes(operation) ? settingsValue("BindingOrder") : settingsValue("TemplateOrder"), order)) settings.selected = selected;
	};
	settingsButton(entry ? "修改" : "添加", () => write(entry ? "update" : "add"), false, "Save", properties.actions);
	if (!entry) content.append(properties.actions);
	if (entry) settingsButton("替换", () => write("replace"), false, "Replace", source);
	settingsButton("删除", () => write("delete"), !entry || references.length > 0, "Delete", properties.actions, references.length ? "模板仍被页面引用" : "未选择模板");
	if (entry) {
		const binding = settingsSection("绑定");
		settingsSelect(binding.section, "层次", "BindingOrder", [["", "默认"], ["Background", "背景"], ["Foreground", "前景"]], bound < 0 ? "" : bindings[bound].ZOrder || "");
		settingsButton(bound < 0 ? "绑定" : "应用", () => write(bound < 0 ? "bind" : "order"), false, "Bind", binding.actions);
		settingsButton("解绑", () => write("unbind"), bound < 0, "Unbind", binding.actions, "当前页未绑定此模板");
		settingsButton("上移", () => write("move", bound - 1), bound <= 0, "Up", binding.actions);
		settingsButton("下移", () => write("move", bound + 1), bound < 0 || bound >= bindings.length - 1, "Down", binding.actions);
		binding.section.append(binding.actions);
	}
}

function renderBookmarkSettings() {
	const tab = documentTab(), settings = tab.settings;
	const entries = settings.data.bookmarks || [];
	if (!entries.length && !state.editing) { settingsElements.Status.textContent = "暂无书签"; return; }
	if (settings.selected >= entries.length) settings.selected = -1;
	if (!state.editing && settings.selected < 0 && entries.length) settings.selected = 0;
	const options = entries.map((entry, index) => [index, entry.Name]);
	if (state.editing) options.unshift([-1, "新增"]);
	settingsSelect(settingsElements.Context, "书签", "Entry", options, settings.selected, value => { settings.selected = Number(value); renderDocumentSettings(); });
	const entry = entries[settings.selected];
	settingsField(settingsElements.Content, "名称", "Name", entry?.Name).required = true;
	renderDestinationFields(settingsElements.Content, entry?.Dest);
	settingsElements.Content.querySelectorAll("input,select").forEach(field => { field.disabled = !state.editing; });
	updateDestinationFields();
	settingsButton("定位", () => {
		settingsElements.Panel.close();
		const d = entry.Dest;
		navigateDestination({type: d.Type, pageID: d.PageID, left: d.Left ?? null, top: d.Top ?? null, right: d.Right ?? null, bottom: d.Bottom ?? null, zoom: d.Zoom ?? null}, false);
	}, !entry, "Locate");
	if (!state.editing) return;
	settingsButton(entry ? "修改" : "添加", async () => {
		if (!settingsElements.Form.reportValidity()) return;
		const bookmark = {Name: settingsValue("Name"), Dest: destinationFromSettings()};
		const selected = settings.selected;
		if (!entry) settings.selected = entries.length;
		if (!await commitSettings("ofdgoChangeBookmark", entry ? "update" : "add", entry?.Name || "", JSON.stringify(bookmark))) settings.selected = selected;
	}, false, "Save");
	settingsButton("删除", () => commitSettings("ofdgoChangeBookmark", "delete", entry.Name, "{}"), !entry, "Delete");
}

function renderPermissionsSettings() {
	const permissions = state.doc?.permissions || {
		declared: false,
		edit: true,
		annot: true,
		export: true,
		signature: true,
		watermark: true,
		printScreen: true,
		print: true,
		copies: -1,
		validPeriod: null,
	};
	const group = settingsSection("权限声明");
	appendInfoLine(group.section, "声明状态", permissions.declared ? "已声明" : "未声明");
	settingsField(group.section, "允许修改", "PermEdit", permissions.edit, "checkbox");
	settingsField(group.section, "允许批注", "PermAnnot", permissions.annot, "checkbox");
	settingsField(group.section, "允许导出", "PermExport", permissions.export, "checkbox");
	settingsField(group.section, "允许签章", "PermSignature", permissions.signature, "checkbox");
	settingsField(group.section, "允许水印", "PermWatermark", permissions.watermark, "checkbox");
	settingsField(group.section, "允许截屏", "PermPrintScreen", permissions.printScreen, "checkbox");
	settingsField(group.section, "允许打印", "PermPrint", permissions.print, "checkbox");
	const copies = settingsField(group.section, "打印份数", "PermCopies", permissions.copies ?? -1, "number");
	copies.min = "-1";
	copies.step = "1";
	if (state.editing) copies.placeholder = "-1 表示不限制";
	const startDate = settingsField(group.section, "生效日期", "PermStartDate", permissions.validPeriod?.startDate || "");
	const endDate = settingsField(group.section, "失效日期", "PermEndDate", permissions.validPeriod?.endDate || "");
	if (state.editing) {
		startDate.placeholder = "YYYY-MM-DD 或 YYYY-MM-DDTHH:MM:SS";
		endDate.placeholder = "YYYY-MM-DD 或 YYYY-MM-DDTHH:MM:SS";
	}
	group.section.querySelectorAll("input,select").forEach(field => { field.disabled = !state.editing; });
	group.section.append(group.actions);
	if (!state.editing) return;
	settingsButton("应用", async () => {
		const rawCopies = String(settingsValue("PermCopies")).trim();
		const parsedCopies = rawCopies === "" ? -1 : Number(rawCopies);
		if (!Number.isInteger(parsedCopies) || parsedCopies < -1) {
			settingsElements.Status.textContent = "打印份数须为不小于 -1 的整数";
			return;
		}
		const start = String(settingsValue("PermStartDate")).trim();
		const end = String(settingsValue("PermEndDate")).trim();
		const payload = {
			edit: Boolean(settingsValue("PermEdit")),
			annot: Boolean(settingsValue("PermAnnot")),
			export: Boolean(settingsValue("PermExport")),
			signature: Boolean(settingsValue("PermSignature")),
			watermark: Boolean(settingsValue("PermWatermark")),
			printScreen: Boolean(settingsValue("PermPrintScreen")),
			print: Boolean(settingsValue("PermPrint")),
			copies: parsedCopies,
			...(start || end ? { validPeriod: { startDate: start, endDate: end } } : {}),
		};
		await commitSettings("ofdgoUpdatePermissions", JSON.stringify(payload));
	}, false, "ApplyPermissions", group.actions);
	settingsButton("清除", () => commitSettings("ofdgoUpdatePermissions", ""), !permissions.declared, "ClearPermissions", group.actions);
}

function renderVPreferencesSettings() {
	const prefs = state.doc?.vPreferences || null;
	const group = settingsSection("视图选项");
	appendInfoLine(group.section, "声明状态", prefs ? "已声明" : "未声明");
	settingsSelect(group.section, "页面布局", "PageLayout", PAGE_LAYOUT_OPTIONS, prefs?.pageLayout || "OneColumn");
	const initialZoomMode = prefs?.zoom != null ? "Custom" : (prefs?.zoomMode || "Default");
	const zoomModeField = settingsSelect(group.section, "缩放模式", "ZoomMode", ZOOM_MODE_OPTIONS, initialZoomMode, value => {
		const zoomInput = document.querySelector("#settingsZoom");
		if (!zoomInput) return;
		const custom = value === "Custom";
		zoomInput.closest("label").hidden = !custom;
		zoomInput.disabled = !custom || !state.editing;
	});
	const zoomField = settingsField(group.section, "缩放比例", "Zoom", prefs?.zoom != null ? String(prefs.zoom) : "1", "number");
	zoomField.min = "0.01";
	zoomField.step = "any";
	zoomField.placeholder = "例如 1.0 表示 100%";
	const customZoom = zoomModeField.value === "Custom";
	zoomField.closest("label").hidden = !customZoom;
	settingsSelect(group.section, "窗口模式", "PageMode", PAGE_MODE_OPTIONS, prefs?.pageMode || "None");
	settingsSelect(group.section, "标题显示", "TabDisplay", TAB_DISPLAY_OPTIONS, prefs?.tabDisplay || "DocTitle");
	settingsField(group.section, "隐藏工具", "HideToolbar", Boolean(prefs?.hideToolbar), "checkbox");
	settingsField(group.section, "隐藏菜单", "HideMenubar", Boolean(prefs?.hideMenubar), "checkbox");
	settingsField(group.section, "隐藏组件", "HideWindowUI", Boolean(prefs?.hideWindowUI), "checkbox");
	group.section.querySelectorAll("input,select").forEach(field => { field.disabled = !state.editing; });
	if (!customZoom) zoomField.disabled = true;
	group.section.append(group.actions);
	if (!state.editing) return;
	settingsButton("应用", async () => {
		const mode = String(settingsValue("ZoomMode"));
		const payload = {
			pageMode: String(settingsValue("PageMode")),
			pageLayout: String(settingsValue("PageLayout")),
			tabDisplay: String(settingsValue("TabDisplay")),
			hideToolbar: Boolean(settingsValue("HideToolbar")),
			hideMenubar: Boolean(settingsValue("HideMenubar")),
			hideWindowUI: Boolean(settingsValue("HideWindowUI")),
		};
		if (mode === "Custom") {
			const zoom = Number(settingsValue("Zoom"));
			if (!Number.isFinite(zoom) || zoom <= 0) {
				settingsElements.Status.textContent = "缩放比例须为大于 0 的数值";
				return;
			}
			payload.zoom = zoom;
		} else {
			payload.zoomMode = mode;
		}
		await commitSettings("ofdgoUpdateVPreferences", JSON.stringify(payload));
	}, false, "ApplyVPreferences", group.actions);
	settingsButton("清除", () => commitSettings("ofdgoUpdateVPreferences", ""), !prefs, "ClearVPreferences", group.actions);
}

function renderExtensionSettings() {
	const entries = settings.data.extensions || [];
	if (!entries.length) settingsElements.Status.textContent = "暂无扩展";
	for (const entry of entries) {
		const section = document.createElement("div");
		section.className = "settings-detail";
		for (const [key, label] of [["AppName", "应用"], ["Company", "单位"], ["AppVersion", "版本"], ["Date", "日期"], ["RefID", "引用"]]) appendInfoLine(section, label, entry[key]);
		for (const property of entry.Property || []) appendInfoLine(section, property.Name, property.Value);
		for (const value of entry.ExtendData || []) appendInfoLine(section, "文件", value);
		for (const value of entry.Data || []) {
			for (const attr of value.Attr || []) appendInfoLine(section, attr.Name.Local, attr.Value);
			const text = document.createElement("pre");
			text.textContent = value.Content;
			section.append(text);
		}
		settingsElements.Content.append(section);
	}
}

function settingsPickControl(field, kind) {
	const wrapper = document.createElement("span");
	wrapper.className = "form-unit settings-pick";
	field.replaceWith(wrapper);
	wrapper.append(field);
	settingsButton("选取", () => beginSettingsPick(kind), false, "PickObject", wrapper);
}

async function beginSettingsPick(kind) {
	const tab = documentTab(), state = tab.state, settings = tab.settings;
	if (!state.editing || settings.busy) return;
	rememberSettingsDraft();
	const page = kind === "style" ? Number(settingsValue("TargetPage")) : settings.page, sessionSeq = state.sessionSeq;
	if (!await pageView.renderPage(page, {fit: false}) || !isForegroundDocument(tab) || sessionSeq !== state.sessionSeq || !settingsElements.Panel.open) return;
	suspendSettings(kind);
}

function suspendSettings(kind) {
	settings.suspended = true;
	const parents = [resourceElements.Panel, el.objectStylePanel].filter(panel => panel.open);
	resourceManager.pick = {sequence: state.openSeq, scope: documentPanelScope(state), status: el.statusText.textContent, settings: kind, parents};
	settingsElements.Panel.close();
	for (const panel of parents) panel.close();
	canvasEditor.enabled = false;
	el.viewerPanel.classList.add("resource-picking");
	setBusy(false);
	setStatus(kind === "locate" ? "定位" : "选取图元");
	el.viewerPanel.focus({preventScroll: true});
}

async function pickSettingsObject(event, picking) {
	const tab = documentTab(), state = tab.state, settings = tab.settings, resourceManager = tab.resources;
	if (picking.settings === "locate") { finishResourcePick(); return; }
	const available = canvasEditor.itemsAt(event).filter(item => isPageGraphicItem(item) && !item.draft
		&& (picking.settings !== "invoice" || item.type === "TextObject")
		&& (picking.settings !== "style" || ["TextObject", "PathObject", "CompositeObject"].includes(item.type))
		&& (picking.settings !== "layer" || item.index === settings.page && !settings.data.page.layers[settings.selected]?.ObjectIDs?.includes(item.id)))
		.map(item => ({ index: item.index, id: item.id, text: item.text }));
	if (!available.length) return;
	const choose = async item => {
		if (!isForegroundDocument(tab) || resourceManager.pick !== picking || picking.scope !== documentPanelScope(state)) return;
		picking.sequence = state.openSeq;
		finishResourcePick();
		if (picking.settings === "invoice") {
			const draft = invoiceCurrent();
			if (draft) { draft.page = item.index; draft.object = item.id; renderDocumentSettings(); }
		} else if (picking.settings === "action") {
			settings.page = item.index;
			settings.object = item.id;
			settings.selected = -1;
			await loadDocumentSettings();
		} else if (picking.settings === "style") {
			const seq = settings.sequence;
			settings.page = item.index;
			settings.object = item.id;
			const targetPage = document.querySelector("#settingsTargetPage");
			if (!targetPage) return;
			targetPage.value = String(item.index);
			await loadSettingsObjects();
			if (!isForegroundDocument(tab) || seq !== settings.sequence || resourceManager.pick && resourceManager.pick !== picking) return;
			const targetObj = document.querySelector("#settingsTargetObject");
			if (!targetObj) return;
			targetObj.value = item.id;
			targetObj.dispatchEvent(new Event("change"));
		} else {
			const field = document.querySelector("#settingsLayerObjects");
			for (const option of field.options) if (option.value === item.id) option.selected = true;
			field.dispatchEvent(new Event("change"));
		}
	};
	if (available.length === 1) await choose(available[0]);
	else resourceChoices(available, item => `${item.id} · ${(item.text || "图元").slice(0, 50)}`, choose);
}

async function locateSettingsObjects(ids) {
	const tab = documentTab(), settings = tab.settings;
	if (settings.busy) return;
	const sequence = settings.sequence, data = await pageView.loadPageData(settings.page);
	if (!isForegroundDocument(tab) || sequence !== settings.sequence || !settingsElements.Panel.open) return;
	const objects = (data.objects || []).filter(item => ids.includes(item.id) && isPageGraphicItem(item));
	if (!objects.length) { settingsElements.Status.textContent = "暂无可见位置"; return; }
	const box = selectionBounds(objects);
	rememberSettingsDraft();
	suspendSettings("locate");
	await focusPageRegion({page: settings.page + 1, ...box}, "图层", "center");
}

async function locateSettingsPage(page) {
	rememberSettingsDraft();
	suspendSettings("locate");
	const area = state.doc.pages[page];
	await focusPageRegion({page: page + 1, x: 0, y: 0, width: area.width, height: area.height}, "模板", "center");
}

async function openResourceManagement() {
	const tab = documentTab();
	if (resourceManager.busy || !state.doc || !state.ready || document.body.hasAttribute("data-busy")) return;
	if (hasPendingCanvasEdit() && !await commitPendingEdit(tab)) return;
	if (!isForegroundDocument(tab) || resourceManager.busy || !state.doc || !state.ready || document.body.hasAttribute("data-busy")) return;
	if (resourceManager.pick) { finishResourcePick(); return; }
	resourceElements.Panel.showModal();
	renderResourceTabs();
	populatePageSelect(resourceElements.Page, state.doc.pageCount || 0, state.pageIndex, index => String(index));
	resourceElements.Page.value = String(state.pageIndex);
	await resourceTask(loadManagedResources);
}

function resetSuspendedSettings(tab) {
	tab.settings.suspended = false;
	tab.settings.panelScope = "";
	tab.settings.drafts.clear();
	tab.settings.views.clear();
	tab.settings.view = "";
	tab.settings.sequence++;
	if (!el.objectStylePanel.open) tab.state.styleTarget = null;
}

async function resumeDocumentPanels(tab) {
	if (!isForegroundDocument(tab) || !tab.state.doc) return;
	if (tab.versionDownload) {
		const {blob, mime, name} = tab.versionDownload;
		tab.versionDownload = null;
		downloadBytes(blob, mime, name);
	}
	for (const [panel, key, refresh, render] of [
		[el.versionPanel, "versionManagement", refreshVersionManagement, renderVersionManagement],
		[el.documentPanel, "documentManagement", refreshDocumentManagement, renderDocumentManagement]
	]) {
		const manager = tab.state[key];
		if (!panel.open || !manager) continue;
		if (!manager.loading && (manager.scope !== documentPanelScope(tab.state) || !manager.entries && !manager.failed)) await refresh(false, tab);
		else if (manager.renderPending) render();
		if (!isForegroundDocument(tab)) return;
	}
	const manager = tab.resources, settings = tab.settings;
	const scope = documentPanelScope(tab.state);
	for (const name of ["fileAction", "pick"]) {
		const intent = manager[name];
		if (!intent || intent.sequence === tab.state.openSeq) continue;
		if (intent.scope === scope) intent.sequence = tab.state.openSeq;
		else {
			if (name === "pick" && intent.settings) resetSuspendedSettings(tab);
			manager[name] = null;
		}
	}
	el.viewerPanel.classList.toggle("resource-picking", Boolean(manager.pick));
	if (manager.pick) canvasEditor.enabled = false;
	if (resourceElements.Panel.open && !manager.busy && (resourceElements.Panel.hasAttribute("data-busy") || resourceElements.List.inert || manager.scope !== scope)) {
		resourceElements.List.inert = false;
		resourceElements.Panel.removeAttribute("data-busy");
		await resourceTask(() => loadManagedResources(tab));
	}
	if (!isForegroundDocument(tab)) return;
	if (settingsElements.Panel.open && !settings.busy && (settingsElements.Form.inert || settings.panelScope !== scope)) {
		settingsElements.Form.inert = false;
		await loadDocumentSettings();
		syncStylePanelTarget(tab);
	}
}

function documentPanelScope(state) {
	return JSON.stringify([documentContentKey(state), state.editorInfo?.revision ?? null]);
}

function renderResourceTabs() {
	renderPanelTabs(resourceElements.Tabs, RESOURCE_KINDS, resourceManager.kind, kind => {
		if (resourceManager.busy || kind === resourceManager.kind) return;
		return resourceTask(async () => {
			rememberResourceView();
			resourceManager.kind = kind;
			renderResourceTabs();
			updateResourceControls();
			await renderResourceList();
		});
	});
}

function rememberResourceView() {
	if (!resourceManager.viewScope || workspace.resourceView !== resourceManager) return;
	resourceManager.views.set(resourceManager.kind, {selected: resourceManager.selected?.id,
		scroll: resourceElements.List.closest(".resource-list-container").scrollTop,
		reference: Number(resourceElements.Reference.value), page: resourceElements.Page.value, object: resourceElements.Object.value});
}

async function resourceTask(action, delay = 0) {
	const tab = documentTab(), resourceManager = tab.resources;
	if (resourceManager.busy) return;
	const manager = resourceManager;
	const current = () => isForegroundDocument(tab) && manager === tab.resources;
	manager.busy = true;
	resourceElements.List.inert = !delay;
	updateResourceControls();
	const showBusy = () => {
		if (current()) resourceElements.Status.textContent = "处理中";
	};
	const timer = delay ? setTimeout(showBusy, delay) : null;
	if (!delay) showBusy();
	resourceElements.Panel.setAttribute("data-busy", "true");
	try {
		await action();
		if (current() && resourceElements.Status.textContent === "处理中") resourceElements.Status.textContent = "";
	} catch (err) {
		if (current()) resourceElements.Status.textContent = resourceError(err.message);
	} finally {
		if (timer !== null) clearTimeout(timer);
		manager.busy = false;
		if (current()) {
			resourceElements.List.inert = false;
			resourceElements.Panel.removeAttribute("data-busy");
			updateResourceControls();
		}
	}
}

function resourceError(message) {
	if (/still referenced/.test(message)) return "资源仍被引用";
	if (/unsupported content/.test(message)) return "引用无法确认";
	if (/empty media|nonempty Audio/.test(message)) return "文件内容为空";
	if (/image mask .*dimensions differ from source/.test(message)) return "蒙版尺寸不符";
	if (/image mask contains non-binary pixel/.test(message)) return "蒙版像素不符";
	return message;
}

async function loadManagedResources(tab = documentTab()) {
	const state = tab.state, resourceManager = tab.resources;
	const sequence = state.openSeq, panelScope = documentPanelScope(state);
	const manager = resourceManager;
	const viewScope = JSON.stringify([tab.id, documentContentKey(state), state.editing]);
	if (resourceManager.viewScope === viewScope) {
		if (isForegroundDocument(tab)) rememberResourceView();
	}
	else {
		resourceManager.views.clear();
		resourceManager.selected = null;
		resourceManager.viewScope = viewScope;
	}
	let items;
	if (resourceManager.scope === panelScope && Array.isArray(resourceManager.items)) {
		items = resourceManager.items;
	} else {
		try { items = await callTabWASM(tab, "ofdgoResources"); }
		finally { manager.requestID = 0; }
	}
	if (tab.closed || sequence !== state.openSeq) return;
	resourceManager.items = items || [];
	if (!isForegroundDocument(tab) || !resourceElements.Panel.open) return;
	workspace.resourceView = manager;
	await renderResourceList();
	if (isForegroundDocument(tab) && sequence === state.openSeq && resourceElements.Panel.open && panelScope === documentPanelScope(state)) resourceManager.scope = panelScope;
}

async function renderResourceList() {
	const tab = documentTab(), resourceManager = tab.resources;
	const items = resourceManager.items.filter(item => item.kind === resourceManager.kind);
	const view = resourceManager.views.get(resourceManager.kind);
	const selected = items.find(item => item.id === view?.selected) || items[0];
	const saved = selected && selected.id === view?.selected ? view : null;
	resourceManager.filteredItems = items;
	resourceManager.start = resourceManager.end = -1;
	resourceElements.Empty.hidden = items.length !== 0;
	const height = parseFloat(getComputedStyle(resourceElements.List).getPropertyValue("--resource-row-height"));
	resourceElements.List.style.height = `${items.length * height}px`;
	resourceElements.List.closest(".resource-list-container").scrollTop = view?.scroll || 0;
	await selectManagedResource(selected, saved?.reference);
	if (!isForegroundDocument(tab) || !resourceElements.Panel.open || resourceManager.selected !== selected) return;
	if (saved && (resourceElements.Page.value !== saved.page || resourceElements.Object.value !== saved.object) && ensurePageSelectOption(resourceElements.Page, saved.page)) {
		resourceElements.Page.value = saved.page;
		await loadResourceTargets(saved.object);
		if (isForegroundDocument(tab)) updateResourceControls();
	}
}

function renderResourceWindow() {
	if (!resourceElements.Panel.open) return;
	const items = resourceManager.filteredItems, list = resourceElements.List;
	const container = list.closest(".resource-list-container");
	const height = parseFloat(getComputedStyle(list).getPropertyValue("--resource-row-height"));
	const viewport = container.clientHeight - container.querySelector(".resource-heading").offsetHeight;
	const start = Math.max(0, Math.min(items.length, Math.floor(container.scrollTop / height)) - 4);
	const end = Math.min(items.length, Math.ceil((container.scrollTop + viewport) / height) + 4);
	if (start === resourceManager.start && end === resourceManager.end) return;
	resourceManager.start = start;
	resourceManager.end = end;
	const focused = list.contains(document.activeElement) ? document.activeElement.dataset.index : null;
	const fragment = document.createDocumentFragment();
	for (let index = start; index < end; index++) {
		const item = items[index], button = document.createElement("button");
		button.type = "button";
		button.className = "resource-option";
		button.dataset.index = String(index);
		button.style.top = `${index * height}px`;
		button.setAttribute("data-selected", String(item === resourceManager.selected));
		button.tabIndex = item === resourceManager.selected ? 0 : -1;
		button.title = item.file || item.name;
		for (const value of [item.name, item.missing ? "缺失" : item.file ? formatBytes(item.size) : item.kind === "Font" ? "外部" : "-", item.complete ? String(item.referenceCount || 0) : "未知"]) {
			const span = document.createElement("span");
			span.textContent = value;
			button.append(span);
		}
		button.addEventListener("click", () => chooseManagedResource(item));
		fragment.append(button);
	}
	list.replaceChildren(fragment);
	list.tabIndex = items.length && !list.querySelector('[data-selected="true"]') ? 0 : -1;
	if (focused != null) (list.querySelector(`[data-index="${focused}"]`) || list).focus({preventScroll: true});
}

async function chooseManagedResource(item) {
	if (item === resourceManager.selected) return;
	await resourceTask(() => {
		resourceElements.Status.textContent = "";
		return selectManagedResource(item);
	}, 150);
}

async function selectManagedResource(item, reference) {
	const same = item?.id === resourceManager.selected?.id && item?.kind === resourceManager.selected?.kind;
	reference ??= same ? Number(resourceElements.Reference.value) : 0;
	releaseResourcePreview();
	resourceManager.selected = item || null;
	renderResourceWindow();
	const previous = resourceElements.List.querySelector('[data-selected="true"]');
	if (previous) { previous.setAttribute("data-selected", "false"); previous.tabIndex = -1; }
	const current = resourceElements.List.querySelector(`[data-index="${resourceManager.filteredItems.indexOf(item)}"]`);
	if (current) { current.setAttribute("data-selected", "true"); current.tabIndex = 0; }
	resourceElements.List.tabIndex = resourceManager.filteredItems.length && !current ? 0 : -1;
	await loadManagedReferences(reference);
}

async function loadManagedReferences(index = 0) {
	const tab = documentTab(), state = tab.state, resourceManager = tab.resources;
	const item = resourceManager.selected, sequence = state.openSeq, panelSequence = resourceManager.sequence;
	const count = item?.referenceCount || 0;
	index = Math.max(0, Math.min(index, count - 1));
	const offset = Math.floor(index / 100) * 100;
	const references = count ? await callTabWASM(tab, "ofdgoResourceReferences", item.kind, item.id, offset, 100) || [] : [];
	if (!isForegroundDocument(tab) || sequence !== state.openSeq || panelSequence !== resourceManager.sequence || !resourceElements.Panel.open || item !== resourceManager.selected) return;
	resourceManager.references = references;
	resourceManager.referenceOffset = offset;
	const roles = {Font: "字体", ResourceID: "资源", Substitution: "替换", ImageMask: "蒙版", Thumbnail: "缩略", AttachID: "附件"};
	const refFragment = document.createDocumentFragment();
	for (let index = 0; index < references.length; index++) {
		const ref = references[index];
		refFragment.append(new Option(`${ref.pageIndex >= 0 ? `第${ref.pageIndex + 1}页` : ref.file}${ref.object ? ` · ${ref.object}` : ""} · ${roles[ref.role] || ref.role}`, String(offset + index)));
	}
	resourceElements.Reference.replaceChildren(refFragment);
	if (!references.length) resourceElements.Reference.add(new Option(!item || item.complete ? "暂无引用" : "引用未知", ""));
	else resourceElements.Reference.value = String(index);
	resourceElements.Reference.title = count ? `${offset + 1}-${offset + references.length} / ${count}` : "";
	const groups = Math.ceil(count / 100);
	if (resourceElements.ReferenceGroup.options.length !== groups) {
		const fragment = document.createDocumentFragment();
		for (let group = 0; group < groups; group++) fragment.append(new Option(`${group + 1} / ${groups}`, String(group)));
		resourceElements.ReferenceGroup.replaceChildren(fragment);
	}
	resourceElements.ReferenceGroup.value = String(offset / 100);
	updateResourceControls();
	await syncResourceReference();
}

function updateResourceControls() {
	const item = resourceManager.selected, editing = state.editing;
	const disabled = resourceManager.busy || !state.doc || document.body.hasAttribute("data-busy");
	for (const button of resourceElements.Tabs.querySelectorAll("button")) button.disabled = disabled;
	resourceElements.Page.disabled = resourceElements.Object.disabled = disabled;
	const referenceCount = item?.referenceCount || 0;
	resourceElements.ReferenceGroup.hidden = referenceCount <= 100;
	resourceElements.ReferenceGroup.disabled = disabled || referenceCount <= 100;
	const actionable = item && ["Audio", "Video", "Attachment"].includes(item.kind);
	resourceElements.Add.hidden = resourceElements.Replace.hidden = resourceElements.Delete.hidden = !editing;
	resourceElements.Rename.hidden = !editing || item?.kind !== "Attachment";
	resourceElements.Rename.disabled = disabled || item?.kind !== "Attachment";
	resourceElements.Add.disabled = disabled;
	resourceElements.Reference.disabled = disabled || !referenceCount;
	const style = item && ["ColorSpace", "DrawParam"].includes(item.kind);
	resourceElements.Preview.disabled = disabled || (!style && (!item?.file || item.missing || item.kind === "Attachment"));
	resourceElements.Preview.textContent = style ? "查看" : "预览";
	resourceElements.Export.disabled = disabled || !item?.file || item.missing;
	resourceElements.Replace.disabled = disabled || !item || item.kind !== "Attachment" && !item.complete;
	resourceElements.Replace.textContent = style ? "修改" : item?.kind === "Font" ? item.file ? "外置" : "嵌入" : "替换";
	resourceElements.Delete.disabled = disabled || !item || item.kind !== "Attachment" && (!item.complete || Boolean(referenceCount));
	resourceElements.Delete.title = item?.kind !== "Attachment" && referenceCount ? "资源仍被引用" : "";
	resourceElements.Locate.disabled = disabled || !referenceCount;
	resourceElements.Binding.hidden = !editing || !actionable;
	const actions = resourceElements.Binding.hidden ? resourceElements.Actions : resourceElements.BindingActions;
	if (resourceElements.Close.parentElement !== actions) actions.append(resourceElements.Close);
	const target = resourceManager.targets.find(target => target.id === resourceElements.Object.value);
	resourceElements.Pick.disabled = disabled || !editing || !actionable;
	resourceElements.Bind.disabled = disabled || !actionable || !target || target.bound;
	resourceElements.Unbind.disabled = disabled || !actionable || !target?.bound;
}

async function syncResourceReference() {
	const tab = documentTab(), resourceManager = tab.resources;
	const reference = resourceManager.references[Number(resourceElements.Reference.value) - resourceManager.referenceOffset];
	if (reference?.pageIndex >= 0 && ensurePageSelectOption(resourceElements.Page, reference.pageIndex)) resourceElements.Page.value = String(reference.pageIndex);
	await loadResourceTargets(reference?.pageIndex >= 0 ? reference.object : "");
	if (isForegroundDocument(tab)) updateResourceControls();
}

async function loadResourceTargets(preferred) {
	const tab = documentTab(), state = tab.state, resourceManager = tab.resources;
	const resource = resourceManager.selected;
	if (preferred === undefined) {
		const reference = resourceManager.references[Number(resourceElements.Reference.value) - resourceManager.referenceOffset];
		preferred = resourceElements.Object.value || (reference?.pageIndex === Number(resourceElements.Page.value) ? reference.object : "");
	}
	resourceManager.targets = [];
	resourceElements.Object.replaceChildren(new Option("选择", ""));
	if (!state.editing || !resource || !["Audio", "Video", "Attachment"].includes(resource.kind)) return;
	const page = Number(resourceElements.Page.value), sequence = state.openSeq;
	const items = await callTabWASM(tab, "ofdgoResourceTargets", page, resource.kind, resource.id);
	if (!isForegroundDocument(tab) || !resourceElements.Panel.open || sequence !== state.openSeq || resource !== resourceManager.selected || page !== Number(resourceElements.Page.value)) return;
	resourceManager.targets = items || [];
	const types = {TextObject: "文字", PathObject: "图形", ImageObject: "图片", CompositeObject: "组合"};
	for (const item of resourceManager.targets) resourceElements.Object.add(new Option(`${item.id} · ${(item.text || types[item.type] || "图元").slice(0, 50)}${item.bound ? " · 已绑定" : ""}`, item.id));
	const selected = canvasEditor.selected;
	if (!preferred && selected?.index === page && !selected.scoped) preferred = selected.id;
	resourceElements.Object.value = resourceManager.targets.some(item => item.id === preferred) ? preferred : "";
}

async function locateManagedResource() {
	const tab = documentTab(), state = tab.state, resourceManager = tab.resources;
	const item = resourceManager.selected, sequence = state.openSeq, scope = documentPanelScope(state);
	if (!item?.referenceCount) return;
	const locations = await callTabWASM(tab, "ofdgoResourceLocations", item.kind, item.id, Number(resourceElements.Reference.value));
	if (!isForegroundDocument(tab) || sequence !== state.openSeq || scope !== documentPanelScope(state) || !resourceElements.Panel.open || item !== resourceManager.selected) return;
	if (!locations?.length) { resourceElements.Status.textContent = "暂无可见位置"; return; }
	const focus = async location => {
		if (!isForegroundDocument(tab) || scope !== documentPanelScope(state) || document.body.hasAttribute("data-busy")) return;
		const openSeq = state.openSeq;
		resourceElements.Panel.close();
		const box = location.bounds;
		await focusPageRegion({page: location.page, x: box.X, y: box.Y, width: box.W, height: box.H}, "资源", "center");
		if (!isForegroundDocument(tab) || openSeq !== state.openSeq || scope !== documentPanelScope(state) || !state.editing) return;
		const target = canvasEditor.pageItems(location.page - 1).find(item => item.id === location.object && !item.scoped);
		if (target) canvasEditor.select(target);
	};
	if (locations.length === 1) await focus(locations[0]);
	else resourceChoices(locations, location => `第${location.page}页 · ${location.object}`, location => resourceTask(() => focus(location)), "选择位置");
}

function resourceChoices(items, label, choose, title = "选择对象") {
	el.objectPickerTitle.textContent = title;
	el.objectPickerList.replaceChildren();
	for (const item of items) {
		const button = document.createElement("button");
		button.type = "button";
		button.className = "button";
		button.textContent = label(item);
		button.addEventListener("click", () => { el.objectPicker.close(); choose(item); });
		el.objectPickerList.append(button);
	}
	el.objectPicker.showModal();
}

async function beginResourcePick() {
	const tab = documentTab(), state = tab.state, resourceManager = tab.resources;
	if (!state.editing || !["Audio", "Video", "Attachment"].includes(resourceManager.selected?.kind)) return;
	const sessionSeq = state.sessionSeq;
	if (!await pageView.renderPage(Number(resourceElements.Page.value), {fit: false})) return;
	if (!isForegroundDocument(tab) || sessionSeq !== state.sessionSeq || !resourceElements.Panel.open) return;
	resourceManager.pick = {sequence: state.openSeq, scope: documentPanelScope(state), status: el.statusText.textContent};
	resourceElements.Panel.close();
	canvasEditor.enabled = false;
	el.viewerPanel.classList.add("resource-picking");
	setBusy(false);
	setStatus("选取图元");
	el.viewerPanel.focus({preventScroll: true});
}

function finishResourcePick(reopen = true) {
	const tab = documentTab(), picking = resourceManager.pick;
	if (!picking) return;
	resourceManager.pick = null;
	el.viewerPanel.classList.remove("resource-picking");
	if (picking.settings && (!reopen || picking.sequence !== state.openSeq)) resetSuspendedSettings(tab);
	if (picking.sequence === state.openSeq) {
		updateEditorTools();
		setBusy(document.body.hasAttribute("data-busy"));
		setStatus(picking.status);
		if (picking.settings) {
			if (reopen) {
				for (const panel of picking.parents) if (!panel.open) panel.showModal();
				settingsElements.Panel.showModal();
				(document.querySelector("#settingsPickObject") || document.querySelector("#settingsPickLayer"))?.focus();
			}
			settings.suspended = false;
		} else if (reopen && !resourceElements.Panel.open) {
			resourceElements.Panel.showModal();
			resourceElements.Pick.focus();
		}
	}
}

function pickResourceObject(event) {
	const tab = documentTab(), state = tab.state, resourceManager = tab.resources;
	const picking = resourceManager.pick;
	if (!picking || event.button !== 0) return;
	event.preventDefault();
	event.stopImmediatePropagation();
	if (resourceManager.busy || document.body.hasAttribute("data-busy")) return;
	if (picking.settings) { pickSettingsObject(event, picking).catch(error => { if (isForegroundDocument(tab)) { finishResourcePick(); settingsElements.Status.textContent = error.message; } }); return; }
	const items = canvasEditor.itemsAt(event).filter(item => !item.scoped && !item.draft);
	if (!items.length) { setStatus("未选中图元"); return; }
	resourceTask(async () => {
		const resource = resourceManager.selected, page = items[0].index;
		const targets = await callTabWASM(tab, "ofdgoResourceTargets", page, resource.kind, resource.id);
		if (!isForegroundDocument(tab) || resourceManager.pick !== picking || picking.scope !== documentPanelScope(state)) return;
		const available = items.filter(item => targets?.some(target => target.id === item.id))
			.map(item => ({ index: item.index, id: item.id, text: item.text }));
		if (!available.length) { setStatus("图元不可绑定"); return; }
		const choose = async item => {
			if (!isForegroundDocument(tab) || resourceManager.pick !== picking || picking.scope !== documentPanelScope(state)) return;
			picking.sequence = state.openSeq;
			finishResourcePick();
			if (ensurePageSelectOption(resourceElements.Page, item.index)) resourceElements.Page.value = String(item.index);
			await loadResourceTargets(item.id);
			if (isForegroundDocument(tab)) resourceElements.Status.textContent = "";
		};
		if (available.length === 1) await choose(available[0]);
		else resourceChoices(available, item => `${item.id} · ${(item.text || "图元").slice(0, 50)}`, item => resourceTask(() => choose(item)));
	});
}

function chooseResourceFile(action) {
	const item = action === "add" ? {kind: resourceManager.kind, id: ""} : resourceManager.selected;
	if (!item) return;
	resourceManager.fileAction = {action, item, sequence: state.openSeq, scope: documentPanelScope(state)};
	resourceElements.File.value = "";
	resourceElements.File.accept = {Audio: "audio/*", Video: "video/*", Image: ".png,.jpg,.jpeg,.bmp,.tif,.tiff,.jb2,.jbig2,.wdp,.hdp,.jxr,.jxl"}[item.kind] || "";
	resourceElements.File.click();
}

async function changeManagedResource(action, item, file) {
	const tab = documentTab(), state = tab.state;
	if (!item || !state.editing) return;
	releaseResourcePreview();
	const page = Number(resourceElements.Page.value), object = resourceElements.Object.value;
	const format = file?.name.includes(".") ? file.name.split(".").at(-1).toUpperCase() : "";
	const revision = state.editorInfo?.revision;
	const changed = item.kind === "Attachment" && action !== "bind" && action !== "unbind"
		? await changeDocument("ofdgoChangeAttachment", null, action, item.id, file ? [file.name] : [], file ? [file] : [])
		: await changeDocument("ofdgoChangeResource", null, action, item.kind, item.id, format, file || null, page, object);
	if (!tab.closed && (changed || state.editorInfo?.revision !== revision)) {
		await loadManagedResources(tab);
		if (!isForegroundDocument(tab)) return;
		if (action === "bind" || action === "unbind") {
			if (ensurePageSelectOption(resourceElements.Page, page)) resourceElements.Page.value = String(page);
			await loadResourceTargets(object);
			if (isForegroundDocument(tab)) resourceElements.Status.textContent = action === "bind" ? "已绑定" : "已解绑";
		}
	}
}

function releaseResourcePreview() {
	resourceManager.sequence++;
	for (const player of resourceElements.Viewer.querySelectorAll("audio, video")) { player.pause(); player.removeAttribute("src"); player.load(); }
	resourceElements.Viewer.replaceChildren();
	resourceElements.Viewer.hidden = true;
	if (resourceManager.url) URL.revokeObjectURL(resourceManager.url);
	resourceManager.url = null;
}

async function previewManagedResource() {
	const tab = documentTab(), state = tab.state, resourceManager = tab.resources;
	const callWASM = (name, ...args) => callTabWASM(tab, name, ...args);
	if (["ColorSpace", "DrawParam"].includes(resourceManager.selected?.kind)) {
		await openResourceSettings(resourceManager.selected.kind, resourceManager.selected.id);
		return;
	}
	const item = resourceManager.selected;
	if (!item?.file) return;
	const sequence = resourceManager.sequence, openSeq = state.openSeq;
	if (state.doc.encryption?.encrypted && !await requestConfirmation("资源将按明文读取，是否继续？")) return;
	if (!isForegroundDocument(tab) || !resourceElements.Panel.open || resourceManager.selected !== item || sequence !== resourceManager.sequence || openSeq !== state.openSeq) return;
	releaseResourcePreview();
	const previewSequence = resourceManager.sequence;
	let requestID = 0;
	let result;
	try {
		result = item.kind === "Font"
			? await callWASM("ofdgoFontPreview", item.id)
			: await callTabWASM(tab, "ofdgoExportResource", JSON.stringify([item.kind, item.id]), null, wasmCallOptions({ onId: id => { requestID = id; } }));
	} catch (error) {
		if (!isForegroundDocument(tab) || previewSequence !== resourceManager.sequence || openSeq !== state.openSeq || !resourceElements.Panel.open) return;
		if (item.kind === "Font") throw new Error("字体无法预览", {cause: error});
		throw error;
	} finally {
		if (requestID && state.exportRequestID === requestID) {
			state.exportRequestID = 0;
			if (isForegroundDocument(tab)) el.cancelExportButton.hidden = !(state.saving || state.exporting);
		}
	}
	if (!isForegroundDocument(tab) || previewSequence !== resourceManager.sequence || openSeq !== state.openSeq || !resourceElements.Panel.open) return;
	const format = item.kind === "Font" ? "svg" : item.format.toLowerCase();
	let previewBlob;
	if (item.kind === "Image" && /^(tiff?|jb2|jbig2|gbig2|wdp|hdp|jxr|jxl|jp2|j2k)$/.test(format)) {
		const preview = await callTabWASM(tab, "ofdgoImagePreview", new Uint8Array(await result.blob.arrayBuffer()), 1600);
		if (!isForegroundDocument(tab) || previewSequence !== resourceManager.sequence || openSeq !== state.openSeq || !resourceElements.Panel.open) return;
		previewBlob = new Blob([preview.bytes], {type: "image/png"});
	} else {
		const mime = {svg: "image/svg+xml", mp3: "audio/mpeg", wav: "audio/wav", ogg: "audio/ogg", m4a: "audio/mp4", mp4: "video/mp4", webm: "video/webm", png: "image/png", jpeg: "image/jpeg", jpg: "image/jpeg", bmp: "image/bmp"}[format] || "application/octet-stream";
		previewBlob = new Blob([result.bytes || result.blob], {type: mime});
	}
	if (resourceManager.url) URL.revokeObjectURL(resourceManager.url);
	resourceManager.url = URL.createObjectURL(previewBlob);
	const image = item.kind === "Image" || item.kind === "Font";
	const element = document.createElement(image ? "img" : item.kind === "Audio" ? "audio" : "video");
	element.src = resourceManager.url;
	if (image) element.alt = item.name;
	else { element.controls = true; element.preload = "metadata"; }
	element.addEventListener("error", () => {
		if (isForegroundDocument(tab) && previewSequence === resourceManager.sequence && openSeq === state.openSeq) resourceElements.Status.textContent = "浏览器无法预览此格式";
	});
	resourceElements.Viewer.replaceChildren(element);
	resourceElements.Viewer.hidden = false;
}

function resourceFileName(item) {
	let name = item.kind === "Font" ? item.file.split("/").at(-1) : item.name;
	if (!name.includes(".") && item.format) name += "." + item.format.toLowerCase();
	return name;
}

function downloadAttachment(attachment) {
	return downloadResource(attachment, "ofdgoExportAttachment", "附件");
}

el.attachmentCancel.addEventListener("click", () => el.attachmentDialog.close());
el.attachmentDialog.addEventListener("cancel", event => { if (el.attachmentForm.inert) event.preventDefault(); });
el.attachmentDialog.addEventListener("close", () => {
	releaseFormFiles(el.attachmentForm);
	el.attachmentForm.reset();
	delete el.attachmentDialog.attachmentEdit;
});
el.attachmentForm.addEventListener("submit", async event => {
	event.preventDefault();
	const owner = documentTab(), edit = el.attachmentDialog.attachmentEdit;
	if (!edit || edit.openSeq !== state.openSeq || !el.attachmentForm.reportValidity()) return;
	const files = Array.from(el.attachmentFile.files);
	const names = edit.action === "rename" ? [el.attachmentName.value] : files.map(file => file.name);
	if (await changeDocument("ofdgoChangeAttachment", null, edit.action, edit.id, names, files)) {
		const foreground = isForegroundDocument(owner);
		documentDialogs.closeFor(owner, el.attachmentDialog);
		if (!foreground) {
			releaseNative(files);
			if (el.attachmentDialog.attachmentEdit === edit) delete el.attachmentDialog.attachmentEdit;
			if (owner.attachmentEdit === edit) owner.attachmentEdit = null;
		} else setStatus(edit.action === "rename" ? "附件已改名" : "附件已添加");
	}
});

function openAttachmentDialog(action, attachment) {
	if (!state.editing || !state.ready || state.exporting || document.body.hasAttribute("data-busy")) return;
	const rename = action === "rename";
	el.attachmentForm.reset();
	el.attachmentDialog.attachmentEdit = {action, id: attachment?.id || "", openSeq: state.openSeq};
	el.attachmentTitle.textContent = rename ? "附件改名" : "添加附件";
	el.attachmentSubmit.textContent = rename ? "确定" : "添加";
	el.attachmentFileRow.hidden = rename;
	el.attachmentFile.required = !rename;
	el.attachmentNameRow.hidden = !rename;
	el.attachmentName.required = rename;
	el.attachmentName.value = attachment?.name || "";
	el.attachmentStatus.textContent = "";
	el.attachmentDialog.showModal();
	(rename ? el.attachmentName : el.attachmentFile).focus();
}

async function saveDocumentImage(resource) {
	if (!resource || !state.doc || document.body.hasAttribute("data-busy")) return;
	const seq = state.openSeq;
	try {
		const image = await callWASM("ofdgoImages", resource);
		if (seq !== state.openSeq) return;
		await downloadResource({id: image.id, fileName: image.name}, "ofdgoExportImages", "图片");
	} catch (err) {
		if (seq === state.openSeq) showError(err, false);
	}
}

el.saveImageButton.addEventListener("click", () => saveDocumentImage(canvasEditor.selected?.imageResource));

async function downloadResource(attachment, api, label) {
	const tab = documentTab(), state = tab.state;
	if (!state.doc || document.body.hasAttribute("data-busy")) {
		return;
	}
	if (state.doc.encryption?.encrypted && !await requestConfirmation(`${label}将按明文下载，是否继续？`)) return;
	const openSeq = state.openSeq;
	const originalDocument = state.doc;
	state.exporting = true;
	updateControls();
	setBusy(true, `正在读取${label}`, null, `正在读取${label}`, tab);
	let file = null;
	try {
		file = nativeHost || window.showSaveFilePicker ? await saveFilePicker({ suggestedName: attachment.fileName }) : null;
		if (tab.closed || state.doc !== originalDocument) {
			return;
		}
		const result = await callTabWASM(tab, api, attachment.id, file);
		if (tab.closed || state.doc !== originalDocument) {
			return;
		}
		if (result.blob) {
			downloadBytes(result.blob, result.mime, attachment.fileName);
		}
		tab.status = `${label}已下载（${formatBytes(result.size)}）`;
		if (isForegroundDocument(tab)) setStatus(tab.status);
	} catch (err) {
		if (isForegroundDocument(tab) && openSeq === state.openSeq) {
			if (err.name === "AbortError") {
				setStatus("下载已取消");
			} else {
				showError(err, false);
			}
		}
	} finally {
		await releaseNative(file);
		state.exporting = false;
		state.exportRequestID = 0;
		setBusy(false, "", 0, "", tab);
		if (isForegroundDocument(tab)) {
			el.cancelExportButton.hidden = !state.saving;
			updateControls();
		}
	}
}

function encryptionMode() {
	const info = state.doc?.encryption;
	if (!info?.encrypted) return "none";
	if (info.layers !== 1 || info.policyRequired) return "keep";
	return info.method === "1.1.1" ? "password" : info.method === "1.1.2" ? "certificate" : "keep";
}

function openEncryptionPanel() {
	if (!state.doc || document.body.hasAttribute("data-busy")) return;
	clearEncryptionForm();
	el.encryptionType.value = encryptionMode();
	el.encryptionKeep.hidden = el.encryptionType.value !== "keep";
	updateEncryptionType();
	el.encryptionPanel.showModal();
}

function updateEncryptionType() {
	const mode = el.encryptionType.value;
	const existing = mode !== "none" && mode === encryptionMode() && !state.encryptionChanged;
	const password = mode === "password" && !existing;
	const certificates = mode === "certificate" && !existing;
	el.encryptionCurrentRow.hidden = !existing;
	el.encryptionCurrent.textContent = mode === "password" ? state.encryptionDirty ? "待保存" : "已加密" : (state.doc?.encryption?.users || []).join("、") || "已加密";
	el.encryptionChange.hidden = mode === "keep";
	el.encryptionUserRow.hidden = el.encryptionPasswordRow.hidden = el.encryptionConfirmRow.hidden = !password;
	el.encryptionCertificatesRow.hidden = !certificates;
	el.encryptionPassword.required = el.encryptionConfirm.required = password;
	el.encryptionCertificates.required = certificates;
	el.encryptionUser.value = mode === "password" && encryptionMode() === mode ? state.doc.encryption.users?.[0] || "" : "";
	el.encryptionPassword.value = el.encryptionConfirm.value = "";
	el.encryptionCertificates.value = "";
	el.encryptionStatus.textContent = mode === "keep" && state.doc?.encryption?.policyRequired ? "请重新选择加密方式" : "";
	el.encryptionSubmit.disabled = mode === "keep" && Boolean(state.doc?.encryption?.policyRequired);
	el.encryptionSubmit.textContent = mode === encryptionMode() && !state.encryptionChanged ? "确定"
		: mode === "none" ? "解密" : mode !== encryptionMode() ? "加密" : mode === "password" ? "改密" : "修改";
}

async function applyEncryption(event) {
	const tab = documentTab(), state = tab.state, wasmSeq = state.wasmSeq;
	const valid = () => !tab.closed && wasmSeq === state.wasmSeq;
	const active = () => valid() && isForegroundDocument(tab);
	const update = action => {
		if (!valid()) return;
		if (active()) action();
		else documentDialogs.updateFor(tab, el.encryptionPanel, () => { if (active()) action(); });
	};
	if (state.saving) { event.preventDefault(); return; }
	event.preventDefault();
	if (!state.doc || document.body.hasAttribute("data-busy") || el.encryptionSubmit.disabled) return;
	const mode = el.encryptionType.value;
	if (mode === encryptionMode() && !state.encryptionChanged) {
		el.encryptionPanel.close();
		return;
	}
	if (mode === "password" && !el.encryptionPassword.value) {
		el.encryptionStatus.textContent = "请输入口令";
		el.encryptionPassword.focus();
		return;
	}
	if (mode === "password" && el.encryptionPassword.value !== el.encryptionConfirm.value) {
		el.encryptionStatus.textContent = "口令不一致";
		el.encryptionConfirm.focus();
		return;
	}
	if (mode === "certificate" && !el.encryptionCertificates.files?.length) {
		el.encryptionStatus.textContent = "请选择接收者证书";
		return;
	}
	const status = mode === "none" ? state.savedEncrypted ? "保存后将解密" : "已取消加密" : mode !== encryptionMode() ? "保存后将加密"
		: mode === "password" ? "保存后将改密" : "保存后将生效";
	const options = mode === "none" ? null : { password: new TextEncoder().encode(el.encryptionPassword.value), userName: el.encryptionUser.value.trim() };
	const certificates = Array.from(el.encryptionCertificates.files || []);
	el.encryptionForm.inert = true;
	setBusy(true, "正在处理文档", null, "", tab);
	try {
		if (mode === "certificate") options.recipients = await encryptionRecipients(certificates);
		if (!valid()) return;
		const prevRevision = state.editorInfo?.revision;
		const doc = await callTabWASM(tab, "ofdgoSetEncryption", options);
		if (!valid()) return;
		if (!state.editorInfo || prevRevision === state.savedRevision) state.savedRevision = doc.revision;
		if (prevRevision !== undefined && prevRevision !== doc.revision && state.savedRevision === doc.revision) state.editorViews.set(doc.revision, { reading: true });
		state.encryptionDirty = state.savedEncrypted || Boolean(doc.encryption?.encrypted);
		state.editorInfo = { revision: doc.revision, canUndo: doc.canUndo, canRedo: doc.canRedo,
			pageCapabilities: doc.pageCapabilities, editWarnings: doc.editWarnings || [] };
		if (!state.editing) state.editorSyncPending = true;
		state.dirty = state.encryptionDirty || doc.revision !== state.savedRevision;
		state.doc.encryption = doc.encryption;
		state.ofdBytes = null;
		tab.status = status;
		updateWorkspaceDirty();
		update(() => { el.encryptionPanel.close(); renderSecurity(); setStatus(status); });
	} catch (err) {
		if (valid()) tab.status = err.message;
		update(() => { el.encryptionStatus.textContent = err.message; });
	} finally {
		options?.password.fill(0);
		update(() => {
			el.encryptionPassword.value = el.encryptionConfirm.value = "";
			el.encryptionForm.inert = false;
		});
		if (valid()) setBusy(false, "", 0, "", tab);
	}
}

async function encryptionRecipients(files) {
	const names = new Set();
	return Promise.all(files.map(async file => {
		const base = file.name.replace(/\.[^.]+$/, "") || "用户";
		let name = base, index = 2;
		while (names.has(name)) name = `${base} ${index++}`;
		names.add(name);
		return {userName:name, certificate:new Uint8Array(await file.arrayBuffer())};
	}));
}

function clearEncryptionForm() {
	releaseFormFiles(el.encryptionForm);
	el.encryptionForm.inert = false;
	el.encryptionPassword.value = "";
	el.encryptionConfirm.value = "";
	el.encryptionUser.value = "";
	el.encryptionCertificates.value = "";
	state.encryptionChanged = false;
}

function renderSecurity() {
	const encryption = state.doc?.encryption;
	el.securityPanel.hidden = !state.doc;
	el.securityEncryption.textContent = state.encryptionDirty ? "待保存" : encryption?.encrypted ? "已加密" : "未加密";
	const methodNames = { "1.1.1": "口令", "1.1.2": "证书" };
	const rawMethods = Array.isArray(encryption?.methods) && encryption.methods.length ? encryption.methods : encryption?.method ? [encryption.method] : [];
	const schemeLabels = rawMethods.map(code => methodNames[code] || code);
	const knownSM4 = rawMethods.length > 0 && rawMethods.every(code => code in methodNames);
	el.securityScheme.textContent = schemeLabels.length > 1 ? `多重（${schemeLabels.join(" + ")}）` : encryption?.layers > 1 && schemeLabels.length <= 1 ? "多重" : schemeLabels[0] || "";
	el.securitySchemeRow.hidden = !encryption?.encrypted;
	el.securityMethod.textContent = knownSM4 ? "SM4-CBC" : "";
	el.securityMethodRow.hidden = !encryption?.encrypted || !knownSM4;
	el.encryptSaveButton.disabled = !state.doc || !state.ready || state.exporting || state.saving || document.body.hasAttribute("data-busy");
	el.verifyButton.disabled = el.encryptSaveButton.disabled;
	el.signButton.disabled = el.encryptSaveButton.disabled;
	el.signatureClear.hidden = !state.editing;
	el.signatureClear.disabled = el.encryptSaveButton.disabled || !state.editing || !!state.doc?.detailsPending || !state.doc?.signatures?.length;
	const scope = `${documentTab().id}:${documentContentKey(state)}`;
	if (!state.doc?.detailsPending || metaContents.get(el.signaturePanel) !== scope) {
		renderMetaContent(el.signatureList, [scope, state.openSeq, state.editorInfo?.revision ?? null, state.doc?.signatures || null, state.doc?.signatureError || "", state.editing], renderSignatures);
		metaContents.set(el.signaturePanel, scope);
	}
	for (const button of el.signatureList.querySelectorAll(".signature-remove")) {
		button.hidden = !state.editing;
		button.disabled = el.signatureClear.disabled;
	}
}

function cancelSigning() {
	if (el.signCancel.disabled) return;
	state.signCanceled = true;
	el.signStatus.textContent = "正在取消操作";
	cancelExport();
}

function finishSealPosition(returnToForm = true) {
	const preview = sealPreview;
	if (!preview) return;
	sealPreview = null;
	if (preview.pointer != null && el.viewerPanel.hasPointerCapture(preview.pointer)) el.viewerPanel.releasePointerCapture(preview.pointer);
	URL.revokeObjectURL(preview.url);
	sealPosition.Layer.remove();
	sealPosition.Image.removeAttribute("src");
	el.viewerPanel.classList.remove("seal-picking");
	const sameTab = !preview.tab || isForegroundDocument(preview.tab);
	if (sameTab) {
		canvasEditor.enabled = preview.enabled;
		if (preview.selection && preview.enabled && state.editing && preview.sequence === state.openSeq) {
			const restored = preview.selection.ids.map(id => canvasEditor.pageItem(preview.selection.index, id)).filter(Boolean);
			if (restored.length) canvasEditor.setSelection(restored);
		}
		if (preview.sidebar && COMPACT_LAYOUT.matches) {
			Object.assign(state, preview.sidebar);
			updateSidebarState();
		}
		setBusy(document.body.hasAttribute("data-busy"));
		if (returnToForm && preview.sequence === state.openSeq && !el.signPanel.open) el.signPanel.showModal();
		if (preview.sequence === state.openSeq) setStatus(preview.status);
	}
}

async function openSealPosition() {
	const tab = documentTab(), state = tab.state, wasmSeq = state.wasmSeq;
	const active = () => !tab.closed && wasmSeq === state.wasmSeq && isForegroundDocument(tab);
	const file = el.signSeal.files?.[0];
	if (!file || !state.doc || document.body.hasAttribute("data-busy")) return;
	const sequence = state.openSeq;
	const range = el.signPages.value.trim(), mode = el.signPlacement.value;
	const keepRatio = document.querySelector("#signKeepRatio").checked, count = state.doc.pageCount;
	let preview;
	setBusy(true, "", 0, "", tab);
	try {
		const selected = await callTabWASM(tab, "ofdgoParsePageRange", range);
		if (!active()) return;
		if (mode === "seam" && selected.length < 2) throw new Error("骑缝签章至少选择两页");
		const data = new Uint8Array(await file.arrayBuffer());
		if (!active()) return;
		const result = await callTabWASM(tab, "ofdgoPreviewSignatureSeal", data, `1-${count}`);
		if (!active() || sequence !== state.openSeq || !el.signPanel.open || file !== el.signSeal.files?.[0]) return;
		const currentSelection = canvasEditor.selected;
		const currentSelectionIDs = currentSelection ? (currentSelection.items || [currentSelection]).map(member => member.id).filter(id => typeof id === "string") : [];
		sealPreview = {tab, pages:result.pages, selected, range, mode, ratio:keepRatio ? result.width / result.height : 0, sequence, enabled:canvasEditor.enabled,
			selection:currentSelectionIDs.length ? {index:currentSelection.index, ids:currentSelectionIDs} : null,
			status:el.statusText.textContent, url:URL.createObjectURL(new Blob([result.svg], {type:"image/svg+xml"}))};
		preview = sealPreview;
		sealPosition.Image.src = sealPreview.url;
		await sealPosition.Image.decode();
		if (sealPreview !== preview) return;
		if (!active() || sequence !== state.openSeq || !el.signPanel.open) {
			finishSealPosition(false);
			return;
		}
		canvasEditor.clearSelection();
		canvasEditor.enabled = false;
		if (COMPACT_LAYOUT.matches) {
			sealPreview.sidebar = {showPages:state.showPages, showMeta:state.showMeta};
			state.showPages = state.showMeta = false;
			updateSidebarState();
		}
		el.viewerPanel.classList.add("seal-picking");
		el.signPanel.close();
		el.signStatus.textContent = "";
		setStatus("拖动选取签章区域，Esc 取消");
		el.viewerPanel.focus({preventScroll:true});
	} catch (error) {
		if (preview && sealPreview === preview) finishSealPosition(active() && sequence === state.openSeq);
		if (active() && sequence === state.openSeq) el.signStatus.textContent = error.message;
	}
	finally {
		if (preview && sealPreview === preview && !active()) finishSealPosition(false);
		else if (preview && sealPreview !== preview) URL.revokeObjectURL(preview.url);
		if (!tab.closed && wasmSeq === state.wasmSeq) setBusy(false, "", 0, "", tab);
	}
}

function sealPointer(event) {
	return pagePoint(event.clientX, event.clientY, sealPreview.surface.getBoundingClientRect(), sealPreview.page, state.rotation);
}

function beginSealDrag(event) {
	const preview = sealPreview;
	if (!preview || preview.confirming || event.button !== 0) return;
	const surface = event.target.closest(".page-surface");
	if (!surface) return;
	event.preventDefault();
	event.stopImmediatePropagation();
	const index = Number(surface.closest(".page-shell").dataset.pageIndex);
	if ((preview.mode === "seam" || preview.selected.length > 1) && !preview.selected.includes(index)) {
		setStatus("请在所选页码范围内定位");
		return;
	}
	preview.page = preview.pages[index];
	preview.surface = surface;
	preview.start = sealPointer(event);
	preview.pointer = event.pointerId;
	preview.box = null;
	sealPosition.Stamp.hidden = true;
	surface.append(sealPosition.Layer);
	el.viewerPanel.setPointerCapture(event.pointerId);
}

function moveSealDrag(event) {
	const preview = sealPreview;
	if (!preview?.start || preview.pointer !== event.pointerId) return;
	event.preventDefault();
	event.stopImmediatePropagation();
	const point = sealPointer(event), start = preview.start, page = preview.page;
	const clamp = (value, max) => Math.max(0, Math.min(max, value));
	const sx = clamp(start.x, page.width), sy = clamp(start.y, page.height);
	const px = clamp(point.x, page.width), py = clamp(point.y, page.height);
	const dx = px - sx, dy = py - sy;
	let width = Math.abs(dx), height = Math.abs(dy);
	const count = preview.mode === "seam" ? preview.selected.length : 1;
	if (preview.ratio) {
		const maxWidth = dx < 0 ? sx : page.width - sx;
		const maxHeight = dy < 0 ? sy : page.height - sy;
		width = Math.min(width, maxWidth, Math.min(height, maxHeight) * preview.ratio / count);
		height = width * count / preview.ratio;
	}
	const x = clamp(dx < 0 ? sx - width : sx, Math.max(0, page.width - width));
	const y = clamp(dy < 0 ? sy - height : sy, Math.max(0, page.height - height));
	preview.box = {x:preview.mode === "seam" ? page.width - x - width : x, y, width:width * count, height};
	sealPosition.Stamp.hidden = false;
	Object.assign(sealPosition.Stamp.style, {left:`${x/page.width*100}%`, top:`${y/page.height*100}%`, width:`${width/page.width*100}%`, height:`${height/page.height*100}%`});
	Object.assign(sealPosition.Image.style, {width:`${count*100}%`, left:`${preview.mode === "seam" ? -preview.selected.indexOf(page.index)*100 : 0}%`});
}

async function confirmSealPosition(event) {
	const preview = sealPreview;
	if (!preview?.start || preview.pointer !== event.pointerId || preview.confirming) return;
	moveSealDrag(event);
	preview.start = null;
	el.viewerPanel.releasePointerCapture(event.pointerId);
	const box = preview.box;
	if (!box || box.width < 0.01 || box.height < 0.01) { sealPosition.Layer.remove(); return; }
	preview.confirming = true;
	const range = preview.mode === "normal" && preview.selected.length === 1 ? String(preview.page.index + 1) : preview.range;
	try {
		await callWASM("ofdgoSignaturePlacement", {...box, pages:range, placement:preview.mode});
		if (sealPreview !== preview || preview.sequence !== state.openSeq) return;
		el.signPages.value = range;
		for (const [name, key] of [["X", "x"], ["Y", "y"], ["Width", "width"], ["Height", "height"]]) el[`sign${name}`].value = String(box[key]);
		finishSealPosition();
	} catch (error) {
		if (sealPreview === preview) { finishSealPosition(); el.signStatus.textContent = error.message; }
	}
}

function updateSignPlacement() {
	const stamp = Boolean(el.signSeal.files?.length);
	el.signPlacementFields.hidden = !stamp;
	el.signPlacement.disabled = !stamp;
	for (const input of [el.signPages, el.signX, el.signY, el.signWidth, el.signHeight]) {
		input.disabled = !stamp;
		input.required = stamp;
	}
	document.querySelector('label[for="signX"]').textContent = el.signPlacement.value === "seam" ? "右侧内缩" : "横向";
}

function updateSignPrepareAll() {
	const multi = (state.doc?.documents?.length || 0) > 1;
	el.signPrepareAllRow.hidden = !multi;
	el.signPrepareAll.disabled = !multi;
}

function updateSignEncryption() {
	const required = Boolean(state.doc?.encryption?.policyRequired);
	el.signEncryptionFields.hidden = !required;
	const mode = required ? el.signEncryptionType.value : "";
	const password = mode === "password";
	const certificates = mode === "certificate";
	el.signEncryptionUserRow.hidden = el.signEncryptionPasswordRow.hidden = el.signEncryptionConfirmRow.hidden = !password;
	el.signEncryptionCertificatesRow.hidden = !certificates;
	el.signEncryptionPassword.required = el.signEncryptionConfirm.required = password;
	el.signEncryptionCertificates.required = certificates;
	if (!password) {
		el.signEncryptionUser.value = "";
		el.signEncryptionPassword.value = "";
		el.signEncryptionConfirm.value = "";
	}
	if (!certificates && el.signEncryptionCertificates.files?.length) {
		releaseNative(Array.from(el.signEncryptionCertificates.files));
		el.signEncryptionCertificates.value = "";
	}
}

async function signDocument(event) {
	const tab = documentTab(), state = tab.state, wasmSeq = state.wasmSeq;
	const valid = () => !tab.closed && wasmSeq === state.wasmSeq;
	const active = () => valid() && isForegroundDocument(tab);
	const update = action => {
		if (!valid()) return;
		if (active()) action();
		else documentDialogs.updateFor(tab, el.signPanel, () => { if (active()) action(); });
	};
	if (state.saving) { event.preventDefault(); return; }
	event.preventDefault();
	if (!state.doc || document.body.hasAttribute("data-busy")) return;
	if (!el.signCertificate.files?.length || !el.signKey.files?.length || !el.signRoots.files?.length) {
		el.signStatus.textContent = "请选择证书、私钥和信任根";
		return;
	}
	const policyRequired = Boolean(state.doc.encryption?.policyRequired);
	const encryptionMode = policyRequired ? el.signEncryptionType.value : "";
	if (encryptionMode === "password") {
		if (!el.signEncryptionPassword.value) {
			el.signStatus.textContent = "请输入口令";
			el.signEncryptionPassword.focus();
			return;
		}
		if (el.signEncryptionPassword.value !== el.signEncryptionConfirm.value) {
			el.signStatus.textContent = "口令不一致";
			el.signEncryptionConfirm.focus();
			return;
		}
	}
	if (encryptionMode === "certificate" && !el.signEncryptionCertificates.files?.length) {
		el.signStatus.textContent = "请选择接收者证书";
		return;
	}
	if (el.signMode.value === "replace" && !await requestConfirmation("替换现有签名，是否继续？")) return;
	if (!active() || !state.doc) return;
	let key;
	let file = null;
	const keyPassword = new TextEncoder().encode(el.signKeyPassword.value);
	const encryptionPassword = encryptionMode === "password" ? new TextEncoder().encode(el.signEncryptionPassword.value) : null;
	const encryptionUser = encryptionMode === "password" ? el.signEncryptionUser.value.trim() : "";
	const encryptionCerts = encryptionMode === "certificate" ? Array.from(el.signEncryptionCertificates.files || []) : [];
	const files = Object.fromEntries(["Key", "Certificate", "Roots", "Intermediates", "Seal"].map(name => [name, Array.from(el[`sign${name}`].files || [])]));
	const options = { keyPassword, pages:el.signPages.value.trim(), placement:el.signPlacement.value,
		x:Number(el.signX.value), y:Number(el.signY.value), width:Number(el.signWidth.value), height:Number(el.signHeight.value),
		mode:el.signMode.value, lock:el.signLock.checked, compression:compressionOptions(el.outputCompression.value) };
	if ((state.doc.documents?.length || 0) > 1) options.prepareAllDocuments = el.signPrepareAll.checked;
	if (policyRequired) options.encryptionMode = encryptionMode;
	const name = `${baseFileName()}_签章.ofd`;
	let credentialsConsumed = false;
	state.exporting = true;
	state.signing = true;
	state.signCanceled = false;
	el.signCancel.disabled = false;
	setBusy(true, "正在签署文档", null, "正在签署文档", tab);
	el.signForm.querySelectorAll("input, select, button[type=submit]").forEach(input => { input.disabled = true; });
	try {
		file = nativeHost || window.showSaveFilePicker ? await saveFilePicker({suggestedName:name, types:[{description:"OFD",accept:{"application/ofd":[".ofd"]}}]}) : null;
		if (!valid() || state.signCanceled) return;
		credentialsConsumed = true;
		el.signKeyPassword.value = "";
		el.signKey.value = "";
		el.signEncryptionPassword.value = "";
		el.signEncryptionConfirm.value = "";
		if (active() && hasPendingCanvasEdit(tab)) {
			setBusy(false, "", 0, "", tab);
			await waitLightEdit(tab);
			if (!active() || state.signCanceled) return;
			if (!await canvasEditor.flushInk() || !active() || state.signCanceled) return;
			if (!await canvasEditor.commitNudge() || !active() || state.signCanceled) return;
			if (!await canvasEditor.commitText() || !active() || state.signCanceled) return;
			if (!await canvasEditor.commitCrop() || !active() || state.signCanceled) return;
			await waitLightEdit(tab);
			if (!active() || state.signCanceled) return;
			setBusy(true, "正在签署文档", null, "正在签署文档", tab);
		}
		key = (await securityFiles({files:files.Key}))[0];
		if (!valid() || state.signCanceled) return;
		const [certificate, roots, intermediates, seal] = await Promise.all(["Certificate", "Roots", "Intermediates", "Seal"].map(name => securityFiles({files:files[name]})));
		Object.assign(options, {key, certificate:certificate[0], roots, intermediates, seal:seal[0] || null});
		if (encryptionMode === "password") {
			options.encryption = { password: encryptionPassword, userName: encryptionUser };
		} else if (encryptionMode === "certificate") {
			options.encryption = { recipients: await encryptionRecipients(encryptionCerts) };
		}
		if (!valid() || state.signCanceled) return;
		await detachOverwrittenSources(file);
		if (!valid() || state.signCanceled) return;
		const result = await callTabWASM(tab, "ofdgoSaveSigned", null, options, file);
		if (!valid()) return;
		if (result.blob) downloadBytes(result.blob, result.mime, name);
		tab.status = "签署已另存";
		update(() => { el.signPanel.close(); setStatus("签署已另存"); });
	} catch (err) {
		if (valid()) tab.status = err.name === "AbortError" ? "签署已取消" : err.message;
		update(() => { el.signStatus.textContent = err.name === "AbortError" ? "签署已取消" : err.message; });
	} finally {
		key?.fill(0);
		keyPassword.fill(0);
		encryptionPassword?.fill(0);
		await releaseNative(credentialsConsumed ? [file, ...files.Key] : file);
		state.signing = false;
		state.exporting = false;
		state.exportRequestID = 0;
		update(() => {
			if (credentialsConsumed) el.signKey.value = "";
			el.signForm.querySelectorAll("input, select, button[type=submit]").forEach(input => { input.disabled = false; });
			el.signCancel.disabled = false;
			if (state.signCanceled) el.signStatus.textContent = "签署已取消";
			updateSignPlacement();
			updateSignPrepareAll();
			updateSignEncryption();
			el.cancelExportButton.hidden = true;
		});
		if (valid()) {
			setBusy(false, "", 0, "", tab);
			if (active()) updateControls();
		}
	}
}

async function securityFiles(input) {
	return Promise.all(Array.from(input.files || [], async file => new Uint8Array(await file.arrayBuffer())));
}

async function verifyDocument(event) {
	event.preventDefault();
	const tab = documentTab(), state = tab.state, wasmSeq = state.wasmSeq;
	const valid = () => !tab.closed && wasmSeq === state.wasmSeq;
	const active = () => valid() && isForegroundDocument(tab);
	const update = action => {
		if (!valid()) return;
		if (active()) action();
		else documentDialogs.updateFor(tab, el.verifyPanel, () => { if (active()) action(); });
	};
	if (!state.doc || document.body.hasAttribute("data-busy")) return;
	const files = Object.fromEntries(["Roots", "Certs", "TimeRoots", "Tokens", "CRLs", "OCSP"].map(name => [name, Array.from(el[`verify${name}`].files || [])]));
	const verifyTimeValue = el.verifyTime.value.trim();
	const options = { requireTimestamp:el.verifyRequireTime.checked, requireRevocation:el.verifyRequireRevocation.checked };
	if (verifyTimeValue) {
		const parsed = new Date(verifyTimeValue);
		if (Number.isNaN(parsed.getTime())) {
			el.verifyStatus.textContent = "验证时间无效";
			el.verifyTime.focus();
			return;
		}
		options.verifyTime = parsed.toISOString();
	}
	setBusy(true, "正在验证签名", null, "正在验证签名", tab);
	el.verifyForm.inert = true;
	try {
		const [roots, certificates, timestampRoots, tokens, crls, ocsp] = await Promise.all(Object.values(files).map(values => securityFiles({files:values})));
		Object.assign(options, {roots, certificates, timestampRoots, tokens, crls, ocsp});
		if (!valid()) return;
		const info = await callTabWASM(tab, "ofdgoVerifySignatures", options);
		if (!valid()) return;
		Object.assign(state.doc, info);
		tab.status = info.signatureCount ? "验签完成" : "无签名";
		update(() => { renderMeta(); el.verifyPanel.close(); setStatus(tab.status); });
	} catch (err) {
		if (valid()) tab.status = err.message;
		update(() => { el.verifyStatus.textContent = err.message; });
	} finally {
		update(() => { el.verifyForm.inert = false; });
		if (valid()) setBusy(false, "", 0, "", tab);
	}
}

async function openExportPanel() {
	const tab = documentTab();
	if (!state.doc || document.body.hasAttribute("data-busy") || formDialogOpen()) return;
	const flushed = flushEditorInputs();
	if (flushed && await flushed === false) return;
	if (hasPendingCanvasEdit() && !await commitPendingEdit(tab)) return;
	if (!isForegroundDocument(tab) || !state.doc || document.body.hasAttribute("data-busy") || formDialogOpen()) return;
	el.exportAll.checked = true;
	el.exportRange.value = "";
	if (state.editing && state.pageSelection.size) {
		el.exportSpecified.checked = true;
		el.exportRange.value = selectedPageRange();
	}
	updateExportControls();
	el.exportPanel.showModal();
	updateExportRange();
}

async function updateExportRange() {
	const specified = el.exportSpecified.checked;
	const value = el.exportRange.value.trim();
	const openSeq = state.openSeq;
	state.exportPages = null;
	el.exportRange.disabled = !specified;
	el.exportRange.removeAttribute("data-invalid");
	el.exportSubmit.disabled = specified;
	el.exportRangeStatus.textContent = specified && value ? "正在校验页码" : "";
	if (!specified || !value) {
		return;
	}
	const current = () => openSeq === state.openSeq && el.exportPanel.open
		&& el.exportSpecified.checked && value === el.exportRange.value.trim();
	try {
		const indices = await callWASM("ofdgoParsePageRange", value);
		if (current()) {
			state.exportPages = indices;
			el.exportSubmit.disabled = false;
			el.exportRangeStatus.textContent = `共${indices.length}页`;
		}
	} catch {
		if (current()) {
			el.exportRange.setAttribute("data-invalid", "true");
			el.exportRangeStatus.textContent = "页码无效";
		}
	}
}

function addBatchFiles(files) {
	let rejected = false;
	let added = false;
	const discarded = [];
	for (const file of files) {
		if (!/\.(ofd|pdf|xps|oxps)$/i.test(file.name)) {
			rejected = true;
			discarded.push(file);
			continue;
		}
		batch.items.push({ file, format: "", pages: "", status: "pending", text: "待转", details: [] });
		added = true;
	}
	if (discarded.length) releaseNative(discarded);
	if (rejected) batchElements.Status.textContent = "仅支持OFD、PDF、XPS";
	if (added && !batch.running) {
		if (!rejected) batchElements.Status.textContent = "";
		setBatchProgress(0, 1);
	}
	renderBatchList();
}

function batchCompletedStatus(status) {
	return status === "done" || status === "ready" || status === "unchanged" || status === "failed";
}

function batchSpacerRow(height) {
	const row = document.createElement("tr");
	row.className = "convert-spacer";
	const cell = row.insertCell();
	cell.colSpan = 5;
	cell.style.height = `${Math.max(0, Math.round(height))}px`;
	return row;
}

function buildBatchRow(item, index) {
	const row = document.createElement("tr");
	row.dataset.batchIndex = String(index);
	const name = row.insertCell();
	const label = document.createElement("span");
	label.className = "convert-name";
	label.textContent = item.file.name;
	label.title = item.file.name;
	name.append(label);
	let detailRow = null;
	if (item.details.length) {
		detailRow = document.createElement("tr");
		detailRow.className = "convert-details";
		const cell = detailRow.insertCell();
		cell.colSpan = 5;
		const details = document.createElement("details");
		const summary = document.createElement("summary");
		summary.textContent = "提示";
		const messages = document.createElement("ul");
		messages.className = "convert-messages";
		messages.tabIndex = 0;
		for (const message of item.details) {
			const entry = document.createElement("li");
			entry.textContent = message;
			messages.append(entry);
		}
		details.append(summary, messages);
		cell.append(details);
	}
	const pagesCell = row.insertCell();
	pagesCell.dataset.label = "页码";
	const pages = document.createElement("input");
	pages.type = "text";
	pages.placeholder = "全部";
	pages.value = item.pages;
	pages.disabled = batch.running;
	pagesCell.append(pages);
	const formatCell = row.insertCell();
	formatCell.dataset.label = "格式";
	const formatControl = document.createElement("span");
	formatControl.className = "convert-format";
	const format = document.createElement("select");
	format.append(new Option("默认", ""), ...batch.formats.map(value => new Option(value.label, value.value)));
	format.value = item.format;
	format.disabled = batch.running;
	formatControl.append(format);
	formatCell.append(formatControl);
	item.cell = row.insertCell();
	item.cell.textContent = item.text;
	item.cell.dataset.status = item.status;
	item.cell.dataset.label = "状态";
	const action = row.insertCell();
	const remove = document.createElement("button");
	remove.type = "button";
	remove.className = "icon-button remove-button";
	remove.title = "移除";
	remove.disabled = batch.running;
	action.append(remove);
	return detailRow ? [row, detailRow] : [row];
}

function renderBatchList(force = true) {
	const total = batch.items.length;
	const virtual = total > 80;
	let start = 0;
	let end = total;
	if (virtual) {
		const container = batchElements.List.closest(".convert-table");
		const rowHeight = Math.max(36, batch.rowHeight || 56);
		const height = container?.clientHeight || 420;
		const top = container?.scrollTop || 0;
		const overscan = 12;
		start = Math.max(0, Math.floor(top / rowHeight) - overscan);
		end = Math.min(total, Math.ceil((top + height) / rowHeight) + overscan);
	}
	if (!force && start === batch.range[0] && end === batch.range[1]) return;
	for (const row of batchElements.List.children) {
		const index = Number(row.dataset.batchIndex);
		if (Number.isInteger(index) && batch.items[index]) batch.items[index].cell = null;
	}
	batch.range = [start, end];
	const fragment = document.createDocumentFragment();
	if (virtual && start > 0) fragment.append(batchSpacerRow(start * (batch.rowHeight || 56)));
	for (let i = start; i < end; i++) fragment.append(...buildBatchRow(batch.items[i], i));
	if (virtual && end < total) fragment.append(batchSpacerRow((total - end) * (batch.rowHeight || 56)));
	batchElements.List.replaceChildren(fragment);
	if (virtual) {
		const sample = batchElements.List.querySelector("tr[data-batch-index]");
		if (sample) {
			const measured = sample.getBoundingClientRect().height;
			if (measured >= 32 && Math.abs(measured - batch.rowHeight) >= 4) batch.rowHeight = measured;
		}
	}
	batchElements.Empty.hidden = total > 0;
	if (force) updateBatchControls();
}

function batchItemFontMode(formatValue) {
	return formatValue === "ofd" ? Number(batchElements.FontMode.value) : 0;
}

function updateBatchControls() {
	for (const name of ["Add", "Clear", "Format", "Compression", "FontMode", "Destination", "DPI"]) batchElements[name].disabled = batch.running;
	const targets = batch.items.length ? batch.items : [null];
	batchElements.FontRow.hidden = !targets.some(item => (item?.format || batchElements.Format.value) === "ofd");
	batchElements.Compression.disabled ||= batchElements.Destination.value !== "archive" && targets.every(item => (item?.format || batchElements.Format.value) === "txt");
	batchElements.Clear.disabled ||= !batch.items.length;
	batchElements.Start.disabled = batch.running || !batch.items.length || !batch.formats.length;
	batchElements.Start.hidden = batch.running;
	batchElements.Cancel.hidden = !batch.running;
	batchElements.Cancel.disabled = batch.canceled;
	batchElements.Close.textContent = batch.running ? "收起" : "关闭";
	batchElements.Count.textContent = batch.items.length ? `${batch.items.length}个文件` : "";
	batchElements.DPIRow.hidden = !targets.some(batchUsesDPI);
	batchElements.DPIValue.textContent = batchElements.DPI.value;
	batchElements.Button.toggleAttribute("data-running", batch.running);
}

function batchUsesDPI(item) {
	const format = item?.format || batchElements.Format.value;
	if (batch.formats.find(value => value.value === format)?.raster) return true;
	if (!item || format === "txt") return false;
	const name = item.file.name || "";
	if (/\.pdf$/i.test(name)) return format !== "pdf" || Boolean(item.pages.trim());
	if (/\.(xps|oxps)$/i.test(name)) return format !== "xps" && format !== "oxps";
	return false;
}

function batchStatus(item, status, text) {
	const previous = item.status;
	if (item.inBatch && previous !== status) {
		if (previous === "running") batch.activeJobs.delete(item);
		if (batchCompletedStatus(previous)) batch.counts.completed = Math.max(0, batch.counts.completed - 1);
		if (previous === "done") batch.counts.done = Math.max(0, batch.counts.done - 1);
		if (previous === "failed") batch.counts.failed = Math.max(0, batch.counts.failed - 1);
		if (status === "running") batch.activeJobs.add(item);
		if (batchCompletedStatus(status)) batch.counts.completed += 1;
		if (status === "done") batch.counts.done += 1;
		if (status === "failed") batch.counts.failed += 1;
	}
	item.status = status;
	item.text = text;
	if (item.cell) {
		item.cell.textContent = text;
		item.cell.dataset.status = status;
	}
}

function scheduleBatchProgress() {
	if (batch.canceled || batch.progressFrame) return;
	batch.progressFrame = requestAnimationFrame(() => {
		batch.progressFrame = 0;
		updateBatchProgress();
	});
}

function batchProgress(item, position, count, progress) {
	if (batch.canceled) return;
	const now = performance.now();
	const previous = item ? item.progress : batch.progress;
	const sameStage = previous?.item === item && previous?.progress.phase === progress.phase;
	if (sameStage && now - previous.updated < 80 && progress.completed !== progress.total) return;
	const current = { item, position, count, progress, started: sameStage ? previous.started : now, updated: now };
	if (item) item.progress = current;
	else batch.progress = current;
	scheduleBatchProgress();
}

function setBatchProgress(value, max = 1, indeterminate = false) {
	if (indeterminate) {
		batchElements.Progress.setAttribute("data-indeterminate", "");
		batchElements.ProgressBar.style.width = "";
		return;
	}
	const limit = Math.max(1, max || 1);
	const current = Math.max(0, Math.min(value || 0, limit));
	batchElements.Progress.removeAttribute("data-indeterminate");
	batchElements.ProgressBar.style.width = `${current / limit * 100}%`;
}

function batchStageLabel(phase, format) {
	if (phase === "compress" || phase === "write.compress" || phase?.includes("compress")) return "压缩";
	if (phase?.startsWith("write.")) return "写入";
	const fontMode = String(batchItemFontMode(format || batchElements.Format.value));
	return { open: "读取", pages: "解析", convert: "转换", prepare: "准备", fonts: { 1: "嵌入", 2: "外置" }[fontMode] || "整理", "fonts.prepare": "准备", "fonts.scan": "检查", "fonts.commit": "整理", resources: "资源", references: "检查", write: "写入", export: "导出", pack: "打包", commit: "保存" }[phase] || "处理";
}

function updateBatchProgress() {
	if (batch.canceled) return;
	for (const item of batch.activeJobs) {
		if (item.status !== "running" || !item.progress) continue;
		const progress = item.progress.progress;
		const stage = batchStageLabel(progress.phase, item.format);
		batchStatus(item, "running", `${stage}${progress.total > 0 ? `\n${progress.completed}/${progress.total}` : ""}`);
	}
	if (!batch.progress) {
		batchElements.Status.textContent = `完成 ${batch.counts.completed}/${batch.jobs.length} · 运行 ${batch.activeJobs.size}`;
		setBatchProgress(batch.counts.completed, batch.jobs.length || 1);
		return;
	}
	const { progress, started } = batch.progress;
	const stage = batchStageLabel(progress.phase);
	const detail = progress.total > 0 ? `${progress.completed}/${progress.total}` : "";
	const seconds = Math.floor((performance.now() - started) / 1000);
	batchElements.Status.textContent = `正在${stage}${detail ? ` · ${detail}` : ""}${seconds ? ` · ${seconds}秒` : ""}`;
	setBatchProgress(progress.completed, progress.total || 1, !(progress.total > 0));
}

function batchCall(slot, name, args, onProgress, ignoreCancel = false) {
	return new Promise((resolve, reject) => {
		if (slot.error) { reject(slot.error); return; }
		if (!ignoreCancel && batch.canceled) { reject(new DOMException("已取消转换", "AbortError")); return; }
		const id = ++batch.sequence;
		batch.requests.set(id, { slot, resolve, reject, onProgress, destination: name === "ofdgoConvertFile" ? args[3] : null });
		try { slot.worker.postMessage({ id, name, args }); }
		catch (err) { batch.requests.delete(id); reject(err); }
	});
}

function startBatchWorker() {
	return new Promise((resolve, reject) => {
		const worker = createEngineWorker({batch: true});
		const slot = { worker, error: null };
		batch.workers.add(slot);
		const fail = async error => {
			slot.cancel = null;
			slot.error = error;
			worker.terminate();
			reject(error);
			for (const [id, request] of batch.requests) {
				if (request.slot !== slot) continue;
				batch.requests.delete(id);
				if (request.destination && request.outputName) {
					try { await request.destination.removeEntry(request.outputName, { recursive: true }); }
					catch (err) { error = new Error(`${error.message}；清理失败：${err.message}`); }
				}
				request.reject(error);
			}
		};
		slot.cancel = () => fail(new DOMException("已取消转换", "AbortError"));
		worker.onerror = event => fail(new Error(event.message || "转换引擎异常"));
		worker.onmessageerror = () => fail(new Error("转换数据传递失败"));
		worker.onmessage = async ({ data }) => {
			if (data.type === "ready") { slot.cancel = null; resolve(slot); return; }
			if (data.type === "exit") { fail(new Error(data.error)); return; }
			if (data.type === "progress") {
				if (!batch.canceled) batchElements.Status.textContent = { download: "正在下载", compile: "正在编译", start: "正在启动" }[data.phase] || "正在准备";
				return;
			}
			const request = batch.requests.get(data.id);
			if (!request) return;
			if (data.type === "font") {
				try {
					const font = batch.localFonts.get(data.name);
					if (!font) throw new Error("系统字体不可用");
					if (!batch.fontData.has(font)) batch.fontData.set(font, fontManager.read(font));
					const bytes = await batch.fontData.get(font);
					if (!slot.error && !worker.closed) {
						try { worker.postMessage({ type: "font", request: data.request, bytes }); } catch {}
					}
				} catch (err) {
					if (!slot.error && !worker.closed) {
						try { worker.postMessage({ type: "font", request: data.request, error: err.message }); } catch {}
					}
				}
				return;
			}
			if (data.type === "output") { request.outputName = data.name; return; }
			if (data.type === "conversion") { request.onProgress?.(data); return; }
			if (data.memory) slot.memory = data.memory;
			batch.requests.delete(data.id);
			if (data.ok) request.resolve(data.data);
			else request.reject(Object.assign(new Error(data.error), { code: data.code, name: data.canceled ? "AbortError" : "Error" }));
		};
	});
}

function cancelBatch() {
	batch.canceled = true;
	if (batch.progressFrame) { cancelAnimationFrame(batch.progressFrame); batch.progressFrame = 0; }
	batchElements.Cancel.disabled = true;
	batch.progress = null;
	batchElements.Status.textContent = "正在取消";
	const request = workspace.batchCredentials;
	if (request) {
		if (request === credentialRequest) finishCredentials(null);
		else {
			workspace.batchCredentials = null;
			request.resolve(null);
		}
	}
	if (batch.confirming && el.confirmPanel.open) el.confirmPanel.close("cancel");
	notifyCredentialsAvailable();
	for (const slot of batch.workers) slot.cancel?.();
	for (const [id, request] of batch.requests) {
		const slot = request.slot;
		if (!slot || slot.error || slot.worker?.closed) continue;
		try { slot.worker.postMessage({ type: "cancel", id }); } catch {}
	}
}

function warnBatch(event) {
	if (batch.running) { event.preventDefault(); event.returnValue = ""; }
}

async function runBatch() {
	if (batch.running || !batch.items.length) return;
	const defaultFormat = batch.formats.find(format => format.value === batchElements.Format.value);
	if (!defaultFormat) return;
	const pageRange = item => item.pages.trim() === "全部" ? "" : item.pages.trim();
	const dpi = Number(batchElements.DPI.value);
	const archive = batchElements.Destination.value === "archive";
	const compression = !archive && batch.items.every(item => (item.format || defaultFormat.value) === "txt") ? { mode: 0 } : compressionOptions(batchElements.Compression.value);
	const backend = state.renderBackend;
	const fontKey = [fontManager.permission, fontManager.records().map(font => [font.id, font.name, font.enabled, font.checksum])];
	for (const item of batch.items) {
		item.inBatch = false;
		const format = batch.formats.find(format => format.value === (item.format || defaultFormat.value));
		const key = JSON.stringify([format.value, pageRange(item), batchUsesDPI(item) ? dpi : 0, archive, backend, fontKey, compression, compatibilityPayload(), batchItemFontMode(format.value)]);
		if (item.settingsKey !== key) {
			item.status = "pending";
			item.text = "待转";
			item.details = [];
			item.settingsKey = key;
		}
	}
	renderBatchList(true);
	let jobs = batch.items.filter(item => item.status !== "done" && item.status !== "unchanged");
	if (!jobs.length) {
		jobs = [...batch.items];
		for (const item of jobs) { item.status = "pending"; item.text = "待转"; item.details = []; }
	}
	batch.running = true;
	batch.canceled = false;
	batch.progress = null;
	batch.jobs = jobs;
	batch.activeJobs.clear();
	batch.counts = { completed: 0, done: 0, failed: 0 };
	setBatchProgress(0, jobs.length || 1);
	for (const item of jobs) {
		item.inBatch = true;
		item.status = "pending";
		item.text = "待转";
	}
	batch.credentials = Promise.resolve();
	const progressTimer = window.setInterval(scheduleBatchProgress, 1000);
	renderBatchList(true);
	window.addEventListener("beforeunload", warnBatch);
	let destination = null;
	let zipFile = null;
	let storage = null;
	let stagingName = "";
	let tempDir = null;
	let packed = false;
	let batchFontKey = "";
	const results = new Array(jobs.length);
	const needsLocalFonts = jobs.some(item => /\.(pdf|xps|oxps)$/i.test(item.file.name) || !["ofd", "txt"].includes(item.format || defaultFormat.value)
		|| (item.format || defaultFormat.value) === "ofd" && batchElements.FontMode.value === "1");
	try {
		if (needsLocalFonts && fontManager.canReadLocal() && (nativeHost || fontManager.permission === "granted") && !fontManager.catalogLoaded) {
			fontManager.queryLocal().catch(() => {});
		}
		if (archive) {
			zipFile = await saveFilePicker({ suggestedName: "转换结果.zip", types: [{ description: "ZIP", accept: { "application/zip": [".zip"] } }] });
			if (nativeHost) {
				tempDir = await nativeHost.createTempDirectory();
				destination = tempDir;
			} else if (navigator.storage?.getDirectory) {
				storage = await navigator.storage.getDirectory();
				stagingName = `ofdgo-convert-${randomID()}`;
				destination = await storage.getDirectoryHandle(stagingName, { create: true });
			}
		} else destination = await directoryPicker();
		if (batch.canceled) return;
		if (needsLocalFonts && fontManager.canReadLocal() && (nativeHost || fontManager.permission === "granted") && !fontManager.catalogLoaded) {
			await fontManager.queryLocal().catch(() => {});
		}
		if (batch.canceled) return;
		batch.localFonts = fontManager.localEntries();
		batch.fontData = new Map();
		batchElements.Status.textContent = "正在准备";
		const first = await startBatchWorker();
		const fonts = await fontManager.files(fontManager.records());
		batchFontKey = fonts.length ? randomID() : "";
		const batchFontArg = batchFontKey || null;
		if (batchFontKey) {
			await batchCall(first, "ofdgoSetBatchFonts", [fonts, batchFontKey]);
			first.fontsReady = true;
		}
		const names = new Set();
		const plans = jobs.map(item => {
			item.details = [];
			const format = batch.formats.find(format => format.value === (item.format || defaultFormat.value));
			const base = item.file.name.replace(/\.[^.]+$/, "").replace(/[<>:"/\\|?*\x00-\x1f]/g, "_").replace(/[. ]+$/g, "") || "document";
			let unique = base;
			const outputName = () => (format.paged ? unique : `${unique}.${format.extension}`).toLowerCase();
			for (let suffix = 2; names.has(outputName()); suffix++) unique = `${base} (${suffix})`;
			names.add(outputName());
			const options = { format: format.value, pages: pageRange(item), dpi, backend, archive, compression, compatibility: compatibilityPayload(), base: unique, credentials: null,
				fontNames: [...batch.localFonts.keys()], fontMode: batchItemFontMode(format.value) };
			return { item, format, options };
		});
		const limits = nativeHost ? await nativeHost.call("batch", {}) : engineLimits();
		const capacity = limits.parallelism;
		const automatic = nativeHost ? capacity : Math.min(capacity, Math.max(1, Math.floor(limits.memoryBytes / (512 << 20))));
		const parallel = Math.min(jobs.length, automatic);
		const workerMemory = (limits.memoryBytes || 0) / parallel;
		let next = 0;
		const run = async initial => {
			let slot = initial;
			while (!batch.canceled && next < plans.length) {
				const position = next++;
				const { item, format, options } = plans[position];
				batchStatus(item, "running", "准备");
				scheduleBatchProgress();
				try {
					if (!slot || slot.error) slot = await startBatchWorker();
					if (!nativeHost && batchFontKey && !slot.fontsReady) {
						await batchCall(slot, "ofdgoSetBatchFonts", [fonts, batchFontKey]);
						slot.fontsReady = true;
					}
					for (;;) {
						try {
							const result = await batchCall(slot, "ofdgoConvertFile", [item.file, options, batchFontArg, destination], progress => batchProgress(item, position, jobs.length, progress));
							results[position] = result.files;
							item.details = (result.warnings || []).map(conversionWarningText);
							for (const font of result.fontChanges || []) item.details.push(`${font.name}：${font.changed ? options.fontMode === 1 ? "已嵌入" : "已外置" : `未处理 · ${fontBindingError(font.reason)}`}`);
							if (result.unchanged && !result.bytes) {
								batchStatus(item, "unchanged", "原样");
								item.details = ["无需转换，源文件未改动"];
							} else batchStatus(item, archive ? "ready" : "done", archive ? "待存" : "完成");
							break;
						} catch (err) {
							if (batch.canceled || !["credentialsRequired", "invalidCredentials", "pdfPassword"].includes(err.code)) throw err;
							const code = err.code === "pdfPassword" ? options.credentials ? "invalidCredentials" : "credentialsRequired" : err.code;
							options.credentials?.password?.fill(0);
							options.credentials?.key?.fill(0);
							options.credentials?.keyPassword?.fill(0);
							const unlock = batch.credentials.then(async () => {
								if (batch.canceled) throw new DOMException("已取消转换", "AbortError");
								const credentials = await requestBatchCredentials(code, err.code === "pdfPassword", item.file.name);
								if (!credentials || batch.canceled) {
									credentials?.password?.fill(0);
									credentials?.key?.fill(0);
									credentials?.keyPassword?.fill(0);
									return null;
								}
								const preservesEncryption = err.code === "pdfPassword" && format.value === "pdf" && compression.mode !== 0 && !options.pages;
								if (!preservesEncryption) {
									batch.confirming = true;
									try {
										if (!await requestConfirmation("转换结果将不保留原加密，是否继续？", null) || batch.canceled) {
											credentials.password?.fill(0);
											credentials.key?.fill(0);
											credentials.keyPassword?.fill(0);
											return null;
										}
									} finally {
										batch.confirming = false;
									}
								}
								return credentials;
							});
							batch.credentials = unlock.then(() => {}, () => {});
							options.credentials = await unlock;
							if (!options.credentials || batch.canceled) throw new DOMException("已取消转换", "AbortError");
						}
					}
				} catch (err) {
					batchStatus(item, err.name === "AbortError" ? "canceled" : "failed", err.name === "AbortError" ? "取消" : "失败");
					item.details = [err.message];
				} finally {
					item.progress = null;
					options.credentials?.password?.fill(0);
					options.credentials?.key?.fill(0);
					options.credentials?.keyPassword?.fill(0);
					if (!nativeHost && slot && (next >= plans.length || slot.memory >= workerMemory)) {
						slot.worker.terminate();
						batch.workers.delete(slot);
						slot = null;
					}
				}
				scheduleBatchProgress();
			}
		};
		const running = Array.from({ length: parallel }, (_, index) => (async () => {
			if (index && !nativeHost) await new Promise(resolve => window.setTimeout(resolve, Math.min(index * 40, 120)));
			await run(index === 0 ? first : null);
		})());
		const settled = await Promise.allSettled(running);
		const failure = settled.find(result => result.status === "rejected");
		if (failure) throw failure.reason;
		const entries = results.flat().filter(Boolean);
		if (archive && entries.length && !batch.canceled) {
			const slot = [...batch.workers].find(slot => !slot.error) || await startBatchWorker();
			const result = await batchCall(slot, "ofdgoPackFiles", [entries, zipFile, compression], progress => batchProgress(null, 0, 1, progress));
			if (result.blob) downloadBytes(result.blob, "application/zip", "转换结果.zip");
			packed = true;
			for (const item of jobs) if (item.status === "ready") batchStatus(item, "done", "完成");
		}
		const unchanged = jobs.reduce((total, item) => total + (item.status === "unchanged" ? 1 : 0), 0);
		batchElements.Status.textContent = `${batch.canceled ? "取消 · " : ""}完成 ${batch.counts.done}${batch.counts.failed ? ` · 失败 ${batch.counts.failed}` : ""}${unchanged ? ` · 原样 ${unchanged}` : ""}`;
	} catch (err) {
		batchElements.Status.textContent = err.name === "AbortError" ? "转换取消" : err.message;
	} finally {
		window.clearInterval(progressTimer);
		if (batch.progressFrame) { cancelAnimationFrame(batch.progressFrame); batch.progressFrame = 0; }
		if (batch.renderFrame) { cancelAnimationFrame(batch.renderFrame); batch.renderFrame = 0; }
		batch.progress = null;
		batch.activeJobs.clear();
		if (archive && !packed) for (const item of jobs) if (item.status === "ready") batchStatus(item, "pending", "待转");
		for (const item of jobs) item.inBatch = false;
		setBatchProgress(batch.counts.completed, jobs.length || 1);
		if (batchFontKey) {
			const slot = [...batch.workers].find(slot => !slot.error);
			if (slot) await batchCall(slot, "ofdgoSetBatchFonts", [null, batchFontKey], null, true).catch(() => {});
		}
		await Promise.all([...batch.workers].map(slot => Promise.resolve(slot.worker.terminate())));
		batch.workers.clear();
		batch.requests.clear();
		if (nativeHost) await nativeHost.release(results, { temporaryOnly: true });
		await releaseNative([zipFile, destination && destination !== tempDir ? destination : null]);
		if (tempDir) {
			try { await nativeHost.removeTempDirectory(tempDir); }
			catch { batchElements.Status.textContent += " · 临时文件清理失败"; }
		}
		batch.fontData?.clear();
		batch.localFonts?.clear();
		if (storage && stagingName) {
			try { await storage.removeEntry(stagingName, { recursive: true }); }
			catch { batchElements.Status.textContent += " · 临时文件清理失败"; }
		}
		batch.running = false;
		window.removeEventListener("beforeunload", warnBatch);
		renderBatchList(true);
	}
}

function compressionOptions(value) {
	const preset = Number(value) || 0;
	return preset > 2 ? { mode: 2, level: preset - 2 } : { mode: preset };
}

async function detachBrowserFile(file) {
	const chunk = 4 * 1024 * 1024;
	const parts = [];
	for (let offset = 0; offset < file.size; offset += chunk) {
		parts.push(new Uint8Array(await file.slice(offset, Math.min(file.size, offset + chunk)).arrayBuffer()));
	}
	return new Blob(parts, { type: file.type || "application/octet-stream" });
}

async function detachOverwrittenSources(file, skipTab = null) {
	if (nativeHost || !file) return;
	for (const candidate of workspace.tabs) {
		if (candidate.closed || candidate === skipTab) continue;
		const sourceFile = candidate.state.sourceFile;
		const handle = candidate.state.sourceHandle;
		if (!(sourceFile instanceof File) || !handle) continue;
		const same = file === handle || await file.isSameEntry?.(handle).catch(() => false);
		if (!same) continue;
		const copy = await detachBrowserFile(sourceFile);
		if (candidate.closed || candidate.state.sourceFile !== sourceFile) continue;
		candidate.state.sourceFile = null;
		candidate.state.sourceHandle = null;
		if (candidate.state.ofdBytes === sourceFile) candidate.state.ofdBytes = copy;
		candidate.worker?.setSource?.(copy);
	}
}

async function exportFile(whole, indices = null, value = el.exportFormat.value, saveAs = true) {
	const tab = documentTab();
	const state = tab.state;
	const callWASM = (name, ...args) => callTabWASM(tab, name, ...args);
	const active = () => isForegroundDocument(tab);
	if (!active()) return;
	if (!state.doc || state.saving || state.exporting || tab.exportPreparing || document.body.hasAttribute("data-busy")) {
		return;
	}
	const initialSaving = value === "ofd";
	if (initialSaving && !state.editorInfo && !state.ofdBytes) {
		return;
	}
	let format = initialSaving ? SAVE_DOCUMENT_FORMATS[0] : exportFormatInfo(value);
	if (!format) {
		return;
	}
	const wasmSeq = state.wasmSeq;
	const sessionSeq = state.sessionSeq;
	const content = documentContentKey(state);
	const valid = () => active() && !tab.closed && tab.state === state
		&& wasmSeq === state.wasmSeq && sessionSeq === state.sessionSeq && content === documentContentKey(state);
	tab.exportPreparing = true;
	try {
		const flushed = flushEditorInputs();
		if (flushed && (await flushed === false || !valid() || document.body.hasAttribute("data-busy"))) return;
		if (hasPendingCanvasEdit() && !await commitPendingEdit(tab)) return;
		if (!valid() || !state.doc || state.saving || state.exporting || document.body.hasAttribute("data-busy")) return;
		if (!initialSaving && state.doc.encryption?.encrypted && !await requestConfirmation("此格式将输出明文，是否继续？")) return;
		if (!valid() || !state.doc || state.saving || state.exporting || document.body.hasAttribute("data-busy")) return;
	} finally {
		tab.exportPreparing = false;
	}
	if (initialSaving && !state.editorInfo && !state.ofdBytes) {
		return;
	}
	let saving = initialSaving;
	const compression = compressionOptions(el.outputCompression.value);
	const outputOptions = compression.mode ? [compression] : [];
	const archive = whole && !saving && !["pdf", "txt", "xps", "oxps"].includes(format.value);
	const label = archive ? "ZIP" : format.label;
	const extension = archive ? "zip" : format.extension;
	const mime = archive ? "application/zip" : format.mime;
	const fileName = saving && indices !== null ? `${baseFileName()}_选页.ofd` : whole ? `${baseFileName()}.${extension}` : pageFileName(extension);
	const pageIndex = state.pageIndex;
	let dpi = exportFormatUsesDPI(format.value) ? currentExportDPI() : 0;
	let action = saving ? saveAs || !state.saveHandle || indices !== null ? "另存" : "保存" : "导出";
	const status = saving ? `正在${action}文档` : whole ? STATUS.exporting : STATUS.pageExporting;
	let retrySaveAs = false;
	let background = false;
	let savedRevision = null;
	let encryptionDirty = false;
	let fontDirty = false;
	let snapshotPrepared = false;
	let snapshotPending = false;
	let finishSave;
	const saveCompletion = saving && indices === null ? new Promise(resolve => { finishSave = resolve; }) : null;
	if (saveCompletion) tab.saveCompletion = saveCompletion;
	state.exporting = true;
	state.saving = saving && indices === null;
	updateControls();
	setBusy(true, "正在生成文件", null, status, tab);
	let file = null;
	let previousHandle = null;
	try {
		file = saving && indices === null && !saveAs ? state.saveHandle : null;
		if (file && !nativeHost) {
			try {
				const permission = await file.queryPermission({mode: "readwrite"});
				if (permission !== "granted" && await file.requestPermission({mode: "readwrite"}) !== "granted") file = null;
			} catch (error) {
				if (!["NotAllowedError", "SecurityError"].includes(error.name)) throw error;
				file = null;
			}
			if (file && state.saveStamp) {
				const current = await file.getFile();
				if (current.size !== state.saveStamp.size || current.lastModified !== state.saveStamp.modified) throw new Error("文件已被修改，请另存");
			}
		}
		if (saving && !file) action = "另存";
		const saveFormats = saving && !file ? SAVE_DOCUMENT_FORMATS : null;
		const pickerTypes = saveFormats
			? saveFormats.map((item) => ({ description: item.label, accept: { [item.mime]: [`.${item.extension}`] } }))
			: [{ description: label, accept: { [mime]: [`.${extension}`] } }];
		file ||= nativeHost || window.showSaveFilePicker ? await saveFilePicker({
			suggestedName: fileName,
			types: pickerTypes,
		}) : null;
		if (tab.closed || wasmSeq !== state.wasmSeq) {
			return;
		}
		if (saveFormats && file) {
			const targetFormat = resolveSaveDocumentFormat(file, saveFormats);
			if (targetFormat.value !== "ofd") {
				saving = false;
				state.saving = false;
				format = targetFormat;
				dpi = 0;
				if (state.doc.encryption?.encrypted) {
					setBusy(false, "", 0, "", tab);
					const confirmed = await requestConfirmation("此格式将输出明文，是否继续？", tab);
					if (tab.closed || wasmSeq !== state.wasmSeq) return;
					if (!confirmed) throw new DOMException(`${action}已取消`, "AbortError");
					if (!valid() || !state.doc) return;
					setBusy(true, "正在生成文件", null, `正在${action}文档`, tab);
				}
			}
		}
		const readingSave = saving && !state.sourceFormat && !state.editorInfo && indices === null && compression.mode === 0;
		const sourceLossySave = saving && Boolean(state.sourceFormat) && !state.editorInfo && !state.doc.encryption?.encrypted && indices === null && compression.mode === 2;
		await detachOverwrittenSources(file, readingSave ? tab : null);
		if (tab.closed || wasmSeq !== state.wasmSeq) {
			return;
		}
		const destination = !nativeHost && file && file === state.saveHandle && state.saveStamp ? {fileHandle: file, saveStamp: state.saveStamp} : file;
		if (saving && indices === null && !readingSave && !sourceLossySave) {
			snapshotPrepared = true;
			savedRevision = state.editorInfo?.revision;
			encryptionDirty = state.encryptionDirty;
			fontDirty = state.fontDirty;
			await callWASM("ofdgoPrepareSave");
			snapshotPending = true;
			if (tab.closed || wasmSeq !== state.wasmSeq) return;
		}
		if (saving && indices === null && !readingSave && !sourceLossySave) {
			background = true;
			state.exporting = false;
			setBusy(false, "", 0, "", tab);
			if (active()) updateControls();
		}
		const result = readingSave
			? { label: "OFD", size: state.ofdBytes.size ?? state.ofdBytes.byteLength, mime, blob: state.ofdBytes }
			: saving ? await callWASM(snapshotPrepared ? "ofdgoSaveSnapshot" : "ofdgoSaveDocument", indices, ...outputOptions, destination) : whole
			? await callWASM("ofdgoExportDocument", format.value, dpi, indices, state.renderBackend, ...outputOptions, file)
			: await callWASM("ofdgoExportPage", pageIndex, format.value, dpi, state.renderBackend, ...outputOptions, file);
		if (snapshotPrepared) snapshotPending = false;
		if (tab.closed || wasmSeq !== state.wasmSeq) {
			return;
		}
		if (readingSave && file) {
			const controller = new AbortController();
			let writer = null, creating = null, aborted = false;
			const abortWriter = () => {
				if (aborted) return;
				aborted = true;
				if (writer) return writer.abort().catch(() => {});
				if (creating) creating.then(w => w?.abort?.().catch(() => {})).catch(() => {});
			};
			state.exportCancel = () => {
				controller.abort();
				abortWriter();
			};
			if (active()) {
				el.cancelExportButton.hidden = false;
				el.cancelExportButton.disabled = false;
			}
			const abortPromise = new Promise((_, reject) => {
				controller.signal.addEventListener("abort", () => reject(new DOMException(`${action}已取消`, "AbortError")), { once: true });
			});
			try {
				if (controller.signal.aborted) throw new DOMException(`${action}已取消`, "AbortError");
				creating = file.createWritable();
				writer = await Promise.race([creating, abortPromise]);
				if (controller.signal.aborted) throw new DOMException(`${action}已取消`, "AbortError");
				const source = result.blob;
				if (!nativeHost && source instanceof Blob && source.size > 2 * 1024 * 1024) {
					const chunk = 2 * 1024 * 1024;
					for (let offset = 0; offset < source.size; offset += chunk) {
						if (controller.signal.aborted) throw new DOMException(`${action}已取消`, "AbortError");
						await Promise.race([writer.write(source.slice(offset, offset + chunk)), abortPromise]);
						if (active()) setProgress("正在保存文件", Math.round(Math.min(source.size, offset + chunk) / source.size * 100));
					}
				} else {
					await Promise.race([writer.write(source, controller.signal), abortPromise]);
				}
				if (controller.signal.aborted) throw new DOMException(`${action}已取消`, "AbortError");
				if (destination?.saveStamp) {
					const current = await file.getFile();
					if (current.size !== destination.saveStamp.size || current.lastModified !== destination.saveStamp.modified) throw new Error("文件已被修改，请另存");
				}
				if (controller.signal.aborted) throw new DOMException(`${action}已取消`, "AbortError");
				await Promise.race([writer.close(controller.signal), abortPromise]);
			} catch (error) {
				await abortWriter();
				throw error;
			} finally {
				state.exportCancel = null;
			}
			delete result.blob;
		}
		if (result.blob) {
			downloadBytes(result.blob, result.mime, fileName);
		}
		if (saving && indices === null && state.editorInfo && (file || result.blob) && savedRevision != null) {
			state.savedRevision = snapshotPrepared ? savedRevision : state.editorInfo.revision;
			if ((!snapshotPrepared || state.editorInfo.revision === savedRevision) && (!snapshotPrepared || state.encryptionDirty === encryptionDirty) && (!snapshotPrepared || state.fontDirty === fontDirty)) {
				state.encryptionDirty = false;
				state.fontDirty = false;
				state.savedEncrypted = Boolean(state.doc?.encryption?.encrypted);
			}
			state.dirty = state.encryptionDirty || state.fontDirty || state.editorInfo.revision !== state.savedRevision;
			if (active()) updatePendingChanges();
			updateWorkspaceDirty();
		}
		if (saving && indices === null && file) {
			if (state.saveHandle && state.saveHandle !== file) previousHandle = state.saveHandle;
			state.saveHandle = file;
			state.fileName = file.name;
			state.saveStamp = null;
			if (!nativeHost) {
				try {
					const current = await file.getFile();
					state.saveStamp = {size: current.size, modified: current.lastModified};
					if (readingSave && (state.sourceFile instanceof File || state.ofdBytes instanceof File)) {
						state.sourceFile = current;
						state.sourceHandle = file;
						if (state.ofdBytes instanceof File) state.ofdBytes = current;
						tab.worker?.setSource?.(current);
					}
				} catch { state.saveHandle = null; }
			}
			if (active()) {
				document.title = `${nativeHost ? "OFDGo" : "OFDGo WebUI"} - ${state.fileName}`;
				el.metaFile.textContent = state.fileName;
			}
		}
		tab.status = `${result.label}已${action}（${formatBytes(result.size)}）`;
		if (active()) setStatus(tab.status);
		return true;
	} catch (err) {
		const permissionDenied = saving && !saveAs && !!state.saveHandle && ["NotAllowedError", "SecurityError"].includes(err.name);
		retrySaveAs = active() && permissionDenied;
		if (!tab.closed && wasmSeq === state.wasmSeq) {
			const canceled = `${action}已取消`;
			tab.status = permissionDenied ? "保存权限不足，请切回文档后另存" : err.name === "AbortError" ? canceled : err.message;
			if (active() && !retrySaveAs) {
				if (el.batchPagesPanel.open) el.batchPagesStatus.textContent = tab.status;
				if (err.name === "AbortError") setStatus(tab.status);
				else showError(err, false);
			}
		}
	} finally {
		try {
			if (snapshotPending) await callWASM("ofdgoDiscardSave").catch(() => {});
			if (previousHandle) await releaseNative(previousHandle);
			if (file && file !== state.saveHandle) await releaseNative(file);
			state.exportCancel = null;
			state.saving = false;
			state.saveRequestID = 0;
			if (!background) {
				state.exporting = false;
				state.exportRequestID = 0;
				if (wasmSeq === state.wasmSeq) setBusy(false, "", 0, "", tab);
			}
			if (active()) {
				el.cancelExportButton.hidden = !state.exportRequestID && !state.exportCancel;
				if (!document.body.hasAttribute("data-busy")) el.progressPanel.hidden = true;
				if (wasmSeq === state.wasmSeq) updateControls();
			} else if (workspace.active === tab) tab.controlsPending = true;
			updateWorkspaceDirty();
			renderDocumentTabs();
		} finally {
			finishSave?.();
			if (tab.saveCompletion === saveCompletion) tab.saveCompletion = null;
			if (!retrySaveAs && !tab.closed && tab.compatibilityPending && !state.wasmExited && active()) syncActiveCompatibility();
		}
	}
	if (retrySaveAs && active() && wasmSeq === state.wasmSeq) return exportFile(whole, indices, value, true);
}

function cancelExport() {
	if (remoteDownload) {
		remoteDownload.abort();
		return;
	}
	const tab = documentTab();
	const target = tab.state;
	if (target.exportCancel && !el.cancelExportButton.disabled) {
		el.cancelExportButton.disabled = true;
		setProgress("正在取消操作", null);
		target.exportCancel();
		return;
	}
	const requestID = operationRequest(tab)?.id || target.exportRequestID || target.saveRequestID;
	if (!requestID || el.cancelExportButton.disabled) {
		return;
	}
	el.cancelExportButton.disabled = true;
	if (state.imageImporting) {
		el.createCancel.disabled = true;
		el.createStatus.textContent = "正在取消操作";
	} else if (state.importing) {
		el.importCancel.disabled = true;
		el.importStatus.textContent = "正在取消操作";
	}
	setProgress("正在取消操作", null);
	cancelOperation(requestID);
}

function releaseMediaPlayers(surface, tab = documentTab()) {
	const players = tab?.state?.mediaPlayers;
	if (players) {
		for (const [id, entry] of [...players]) {
			if (surface && (entry.surface !== surface || entry.floating)) continue;
			releaseMediaPlayer(id, entry, tab);
		}
	}
	if (!surface && tab) {
		for (const dialog of document.querySelectorAll(`dialog.media-dialog[data-tab-id="${tab.id}"]`)) {
			dialog.close();
			dialog.remove();
		}
	}
}

function clearSurfaceMediaFlag(surface, players) {
	if (!surface || surface.dataset.hasMedia !== "1") return;
	if (surface.querySelector(":scope > .page-media")) return;
	if (players) {
		for (const item of players.values()) {
			if (item.surface === surface && !item.floating && item.element) return;
		}
	}
	delete surface.dataset.hasMedia;
}

function releaseMediaPlayer(id, entry, tab = documentTab()) {
	const players = tab?.state?.mediaPlayers;
	if (players?.get(id) !== entry) return;
	players.delete(id);
	for (const [requestID, request] of wasmRequests) {
		if (request.tab === tab && request.mediaID === id) cancelOperation(requestID);
	}
	entry.finish?.();
	closeMediaWindow(entry);
	const parentSurface = entry.element?.parentElement?.classList?.contains("page-surface") ? entry.element.parentElement : null;
	if (entry.element) {
		entry.element.pause();
		entry.element.removeAttribute("src");
		entry.element.load();
		entry.element.remove();
	}
	clearSurfaceMediaFlag(parentSurface, players);
	if (entry.surface && entry.surface !== parentSurface) clearSurfaceMediaFlag(entry.surface, players);
	if (entry.url) URL.revokeObjectURL(entry.url);
}

function closeFloatingMediaPlayers(tab = documentTab()) {
	const players = tab?.state?.mediaPlayers;
	if (!players?.size) return false;
	let closed = false;
	for (const [id, entry] of [...players]) {
		if (entry.dialog || entry.floating) {
			releaseMediaPlayer(id, entry, tab);
			closed = true;
		}
	}
	return closed;
}

document.addEventListener("keydown", event => {
	if (event.key !== "Escape" || event.defaultPrevented || formDialogOpen() || documentDialogs?.applicationOpen?.()
		|| canvasEditor.input || canvasEditor.crop || canvasEditor.drag || canvasEditor.nudge || resourceManager.pick || sealPreview) return;
	if (closeFloatingMediaPlayers()) {
		event.preventDefault();
		event.stopPropagation();
	}
});

function closeMediaWindow(entry) {
	const dialog = entry.dialog;
	if (!dialog) return;
	const restoreFocus = dialog.contains(document.activeElement);
	entry.dialog = null;
	dialog.close();
	dialog.remove();
	if (restoreFocus && entry.opener?.isConnected) entry.opener.focus({ preventScroll: true });
	entry.opener = null;
}

function placeMediaPlayer(id, entry, tab = documentTab()) {
	const box = entry.placement;
	if (!box) return;
	const element = entry.element;
	const players = tab?.state?.mediaPlayers;
	const prevSurface = element.parentElement?.classList?.contains("page-surface") ? element.parentElement : null;
	entry.finish?.();
	if (box.floating) {
		element.removeAttribute("style");
		if (!entry.dialog) {
			const dialog = document.createElement("dialog");
			dialog.className = "form-dialog media-dialog";
			if (tab?.id != null) dialog.dataset.tabId = String(tab.id);
			const label = entry.kind === "Video" ? "视频" : "音频";
			const header = document.createElement("div");
			header.className = "form-title";
			const title = document.createElement("span");
			title.textContent = `${label}播放`;
			const close = document.createElement("button");
			close.type = "button";
			close.className = "small-button";
			close.textContent = "关闭";
			close.title = `关闭${label}`;
			close.addEventListener("click", () => releaseMediaPlayer(id, entry, tab));
			dialog.addEventListener("keydown", event => {
				if (event.key !== "Escape") return;
				event.preventDefault();
				event.stopPropagation();
				releaseMediaPlayer(id, entry, tab);
			});
			dialog.addEventListener("close", () => {
				if (entry.dialog === dialog) releaseMediaPlayer(id, entry, tab);
			});
			header.append(title, close);
			dialog.append(header, element);
			entry.opener = document.activeElement;
			entry.dialog = dialog;
			document.body.append(dialog);
			dialog.show();
		} else if (element.parentElement !== entry.dialog) {
			entry.dialog.append(element);
		}
		clearSurfaceMediaFlag(prevSurface, players);
		if (entry.surface && entry.surface !== prevSurface) clearSurfaceMediaFlag(entry.surface, players);
	} else {
		entry.surface.append(element);
		entry.surface.dataset.hasMedia = "1";
		if (prevSurface && prevSurface !== entry.surface) clearSurfaceMediaFlag(prevSurface, players);
		closeMediaWindow(entry);
		const cx = (box.x + box.width / 2) / box.pageWidth * 100;
		const cy = (box.y + box.height / 2) / box.pageHeight * 100;
		element.style.left = `${cx}%`;
		element.style.top = `${cy}%`;
		element.style.bottom = "";
		element.style.transformOrigin = "50% 50%";
		element.style.transform = "translate(-50%, -50%) rotate(calc(-1 * var(--surface-rotation, 0deg))) scale(calc(1 / var(--surface-scale, 1)))";
		element.style.width = `calc(${box.width / box.pageWidth * 100}% * var(--surface-scale, 1))`;
		if (entry.kind === "Video") {
			element.style.height = `calc(${box.height / box.pageHeight * 100}% * var(--surface-scale, 1))`;
		} else {
			element.style.height = "";
		}
		pageView.syncSurfaceOverlayScale(entry.surface);
	}
	entry.placement = null;
	element.currentTime = 0;
}

async function playMediaAction(link, page, surface) {
	const tab = documentTab(), state = tab.state;
	const action = link.sound || link.movie;
	const id = action?.resourceID;
	if (!id || !surface || !page) return;
	const operator = link.sound ? "Play" : action.operator || "Play";
	if (!["Play", "Stop", "Pause", "Resume"].includes(operator)) return;
	const players = state.mediaPlayers ||= new Map();
	let entry = players.get(id);
	if (operator === "Stop" || operator === "Pause") {
		if (entry) entry.operation = (entry.operation || 0) + 1;
		if (operator === "Stop") {
			if (entry) releaseMediaPlayer(id, entry, tab);
		} else if (entry) {
			entry.paused = true;
			entry.element?.pause();
		}
		return;
	}
	if (operator === "Resume" && (!entry || entry.element?.ended || !entry.paused && !entry.element?.paused)) return;
	const seq = state.openSeq;
	try {
		if (!entry) {
			entry = { surface };
			players.set(id, entry);
			entry.pending = callTabWASM(tab, "ofdgoExportMedia", id, null).then(data => {
				if (tab.closed || !isForegroundDocument(tab) || seq !== state.openSeq || players.get(id) !== entry) {
					if (players.get(id) === entry) releaseMediaPlayer(id, entry, tab);
					return;
				}
				if (!entry.floating && !entry.surface.isConnected) {
					releaseMediaPlayer(id, entry, tab);
					return;
				}
				const element = document.createElement(data.kind === "Video" ? "video" : "audio");
				entry.kind = data.kind;
				entry.element = element;
				entry.url = URL.createObjectURL(data.blob);
				element.src = entry.url;
				element.controls = true;
				element.className = "page-media";
				element.addEventListener("error", () => {
					entry.finish?.();
					if (isForegroundDocument(tab) && seq === state.openSeq && players.get(id) === entry) setStatus("媒体无法播放");
				});
				placeMediaPlayer(id, entry, tab);
			}, err => {
				if (players.get(id) === entry && !entry.element) players.delete(id);
				throw err;
			});
		}
		if (operator === "Play") {
			entry.surface = surface;
			const box = link.movie && link.playbackBox ? link.playbackBox : link;
			entry.floating = !!link.movie && !link.playbackBox || !!link.sound && !(link.width > 0 && link.height > 0);
			entry.placement = { x: box.x, y: box.y, width: box.width, height: box.height, pageWidth: page.width, pageHeight: page.height, floating: entry.floating };
		}
		entry.paused = false;
		const operation = entry.operation = (entry.operation || 0) + 1;
		await entry.pending;
		if (tab.closed || !isForegroundDocument(tab) || seq !== state.openSeq || players.get(id) !== entry || operation !== entry.operation || !entry.element?.isConnected) return false;
		const element = entry.element;
		if (link.sound) {
			element.volume = Math.max(0, Math.min(100, action.volume ?? 100)) / 100;
			element.loop = !!action.repeat;
		}
		placeMediaPlayer(id, entry, tab);
		let ended;
		if (link.sound && action.synchronous && !action.repeat) {
			ended = new Promise(resolve => {
				entry.finish = event => {
					element.removeEventListener("ended", entry.finish);
					entry.finish = null;
					resolve(event?.type === "ended");
				};
				element.addEventListener("ended", entry.finish);
			});
		}
		try { await element.play(); } catch (err) { entry.finish?.(); throw err; }
		if (ended) return await ended;
	} catch (err) {
		if (players.get(id) === entry && !entry?.element) players.delete(id);
		if (isForegroundDocument(tab) && seq === state.openSeq) setStatus(err.message || "媒体无法播放");
		return false;
	}
}

function pageLinkTarget(link, page, surface, openAction) {
	if (link.sound || link.movie) {
		return { href: "#", title: link.sound ? "音频播放" : "视频播放", activate: (currentSurface = surface) => playMediaAction(link, page, currentSurface) };
	}
	if (link.dest) {
		const target = pageIndexByID(state.doc.pages, link.dest.pageID);
		return { href: target < 0 ? "#" : `#page-${target + 1}`, title: target < 0 ? "文档链接" : `第${target + 1}页`, activate: () => navigateDestination(link.dest, openAction, page?.index ?? state.pageIndex) };
	}
	if (link.attachment) {
		return { href: "#", title: link.fileName ? `下载附件：${link.fileName}` : "下载附件", activate: () => {
			if (!link.fileName) { setStatus("附件不存在"); return; }
			return downloadAttachment({ id: link.attachment, fileName: link.fileName });
		} };
	}
	let url;
	try { url = new URL(link.uri); } catch { return null; }
	if (url.protocol !== "http:" && url.protocol !== "https:") return null;
	if (nativeHost && url.origin === location.origin) return null;
	return { href: url.href, title: url.href, external: true, activate: () => { window.open(url.href, "_blank", "noopener,noreferrer"); } };
}

function mountPageLinks(page, surface) {
	if (!page || !(page.width > 0 && page.height > 0)) return;
	const groups = new Map();
	const mounted = new Map();
	for (const [index, link] of (page.links || []).entries()) {
		const target = pageLinkTarget(link, page, null);
		if (!target) continue;
		target.order = index;
		const key = link.group ? JSON.stringify([link.group, link.x, link.y, link.width, link.height, link.path]) : index;
		if (!groups.has(key)) groups.set(key, { link, targets: [] });
		groups.get(key).targets.push(target);
	}
	for (const { link, targets } of groups.values()) {
		const anchor = document.createElement("a");
		anchor.className = "page-link";
		anchor.href = targets[0].href;
		anchor.title = targets[0].title;
		mounted.set(anchor, { link, targets });
		if (!link.group && targets[0].external) {
			anchor.target = "_blank";
			anchor.rel = "noopener noreferrer";
		} else {
			anchor.addEventListener("click", async event => {
				event.preventDefault();
				if (document.body.hasAttribute("data-busy")) return;
				state.openActionTask = null;
				state.openActionPending = null;
				const openSeq = state.openSeq;
				let actions = targets;
				if (event.detail && link.group) {
					const matches = new Set();
					for (const node of document.elementsFromPoint(event.clientX, event.clientY)) {
						const entry = mounted.get(node.closest(".page-link"));
						if (entry?.link.group === link.group) entry.targets.forEach(target => matches.add(target));
					}
					actions = [...matches].sort((a, b) => a.order - b.order);
				}
				const currentSurface = anchor.closest(".page-surface");
				for (const target of actions) {
					if (openSeq !== state.openSeq) break;
					if (await target.activate(currentSurface) === false) break;
				}
			});
		}
		anchor.style.left = `${link.x / page.width * 100}%`;
		anchor.style.top = `${link.y / page.height * 100}%`;
		anchor.style.width = `${link.width / page.width * 100}%`;
		anchor.style.height = `${link.height / page.height * 100}%`;
		if (link.path) {
			anchor.classList.add("page-region-link");
			const region = document.createElementNS(SVG_NAMESPACE, "svg");
			region.setAttribute("viewBox", `${link.x} ${link.y} ${link.width} ${link.height}`);
			const path = document.createElementNS(SVG_NAMESPACE, "path");
			path.setAttribute("d", link.path);
			region.append(path);
			anchor.append(region);
		}
		surface.append(anchor);
	}
}

function destinationPoint(page, x, y) {
	if (state.rotation === 90) return { x: page.height - y, y: x };
	if (state.rotation === 180) return { x: page.width - x, y: page.height - y };
	if (state.rotation === 270) return { x: y, y: page.width - x };
	return { x, y };
}

async function navigateDestination(dest, openAction, sourcePage = state.pageIndex) {
	if (document.body.hasAttribute("data-busy") && !openAction?.initial) return;
	if (openAction && state.openActionTask !== openAction) return false;
	const index = pageIndexByID(state.doc.pages, dest.pageID);
	if (index < 0) {
		setStatus("目标页面不存在");
		return;
	}
	if (!["XYZ", "Fit", "FitH", "FitV", "FitR"].includes(dest.type)) {
		setStatus("暂不支持此跳转方式");
		return;
	}
	const tab = documentTab(), navigationState = state, seq = state.openSeq, scale = state.scale;
	const currentScale = pageView.pageScale(pageView.currentPageInfo()), fitMode = state.fitMode, inlineSpace = pageView.pageSpace();
	const previousBlockSpace = pageView.pageBlockSpace();
	const previousNode = pageView.pageShell(state.pageIndex), previous = previousNode?.getBoundingClientRect(), viewport = el.viewerPanel.getBoundingClientRect();
	const previousRowHeight = state.pageWindow?.rows[pageView.pageRowIndex(state.pageWindow, state.pageIndex)]?.height ?? previous?.height;
	const previousTopSpace = fitMode === "height" && !state.continuous && Number.isFinite(previousRowHeight)
		? Math.max(previousBlockSpace, (el.viewerPanel.clientHeight - previousRowHeight) / 2)
		: previousBlockSpace;
	const rawTop = previous ? viewport.top + el.viewerPanel.clientTop - previous.top - previousNode.clientTop : 0;
	const previousTop = rawTop > 0 ? rawTop : Math.min(0, rawTop + previousTopSpace);
	const current = {
		left: previous ? (viewport.left + el.viewerPanel.clientLeft + inlineSpace - previous.left - previousNode.clientLeft) / (MM_TO_PX * currentScale) : 0,
		top: previous ? previousTop / (MM_TO_PX * currentScale) : 0,
		zoom: currentScale,
	};
	const manageBusy = !openAction?.initial && !state.exporting;
	if (manageBusy) setBusy(true, "正在渲染页面", 35, "正在渲染页面");
	const navigation = state.pageNavigation = { openSeq: seq, index };
	let landed = false;
	try {
		if (!await pageView.renderPage(index, { fit: false, scroll: false, keepBusy: true, openAction, navigation })) return false;
		if (openAction && state.openActionTask !== openAction) return false;
		if (seq !== state.openSeq || state.pageIndex !== index || state.pageNavigation !== navigation) return;
		const page = state.doc.pages[index], size = pageView.pageViewSize(page);
		const origin = destinationPoint(page, 0, 0), xAxis = destinationPoint(page, 1, 0), yAxis = destinationPoint(page, 0, 1);
		const view = await callWASM("ofdgoDestinationView", JSON.stringify({
			sourcePage,
			dest,
			matrix: [xAxis.x - origin.x, xAxis.y - origin.y, yAxis.x - origin.x, yAxis.y - origin.y, origin.x, origin.y],
			viewport: {
				width: Math.max(1, el.viewerPanel.clientWidth - inlineSpace * 2) / MM_TO_PX,
				height: Math.max(1, el.viewerPanel.clientHeight - inlineSpace * 2) / MM_TO_PX,
				current,
				pageBounds: { xMin: 0, yMin: 0, xMax: size.width, yMax: size.height },
			},
		}));
		if (openAction && state.openActionTask !== openAction) return false;
		if (seq !== state.openSeq || state.pageIndex !== index || state.pageNavigation !== navigation) return;
		let point, omitInline = false, fitSinglePageWidth = false;
		const sideways = state.rotation % 180 !== 0;
		const isFitHWidth = dest.type === "FitH" && !sideways || dest.type === "FitV" && sideways;
		if (view) {
			if (view.keepPosition && openAction && index === sourcePage) return;
			if (view.fitMode === "height") {
				pageView.fitHeight(false);
				pageView.scrollToPage(index);
				landed = true;
				return;
			}
			if (view.fitMode === "width") {
				if (state.pageLayout > 1 && isFitHWidth) {
					const singleWidth = Math.max(1, el.viewerPanel.clientWidth - inlineSpace * 2);
					pageView.setScale(Math.min(4, singleWidth / Math.max(1, size.width * MM_TO_PX)), false, "free");
					fitSinglePageWidth = true;
				} else {
					pageView.fitWidth(false);
				}
			} else if (view.fitMode === "" && fitMode !== "free") {
				pageView.applyFit(false);
			} else {
				pageView.setScale(view.zoom, false);
			}
			point = { x: view.left, y: view.top };
			omitInline = Boolean(view.keepLeft);
		} else {
			const width = Math.max(1, el.viewerPanel.clientWidth - inlineSpace * 2), height = Math.max(1, el.viewerPanel.clientHeight - inlineSpace * 2);
			if (dest.type === "Fit") {
				pageView.fitHeight(false);
				pageView.scrollToPage(index);
				landed = true;
				return;
			} else if (dest.type === "FitH" || dest.type === "FitV") {
				const horizontal = sideways ? dest.type === "FitV" : dest.type === "FitH";
				if (horizontal) {
					if (state.pageLayout > 1) {
						pageView.setScale(Math.min(4, width / Math.max(1, size.width * MM_TO_PX)), false, "free");
						fitSinglePageWidth = true;
					} else {
						pageView.fitWidth(false);
					}
					omitInline = true;
				} else {
					pageView.setScale(height / Math.max(1, size.height * MM_TO_PX), false);
				}
				const omit = dest.type === "FitH" ? dest.top == null : dest.left == null;
				if (omit) {
					point = { x: 0, y: 0 };
					omitInline = true;
				} else {
					const rotated = destinationPoint(page, dest.type === "FitV" ? (dest.left ?? 0) : 0, dest.type === "FitH" ? (dest.top ?? 0) : 0);
					point = horizontal ? { x: 0, y: rotated.y } : { x: rotated.x, y: 0 };
				}
			} else if (dest.type === "FitR") {
				const left = dest.left ?? 0, top = dest.top ?? 0;
				if (dest.right == null || dest.bottom == null || dest.right <= left || dest.bottom <= top) return;
				const a = destinationPoint(page, left, top), b = destinationPoint(page, dest.right, dest.bottom);
				const minX = Math.min(a.x, b.x), minY = Math.min(a.y, b.y);
				const rectW = Math.abs(b.x - a.x), rectH = Math.abs(b.y - a.y);
				const zoom = Math.max(0.2, Math.min(4, Math.min(width / rectW, height / rectH) / MM_TO_PX));
				pageView.setScale(zoom, false);
				const viewW = width / (MM_TO_PX * zoom);
				const viewH = height / (MM_TO_PX * zoom);
				point = { x: minX + (rectW - viewW) / 2, y: minY + (rectH - viewH) / 2 };
			} else {
				const keepZoom = dest.zoom == null || !(dest.zoom > 0);
				if (keepZoom && dest.left == null && dest.top == null && openAction && index === sourcePage) return;
				if (!keepZoom) pageView.setScale(dest.zoom, false);
				else if (fitMode !== "free") pageView.applyFit(false);
				else pageView.setScale(scale, false);
				const omitX = sideways ? dest.top == null : dest.left == null;
				const omitY = sideways ? dest.left == null : dest.top == null;
				const rotated = destinationPoint(page, dest.left ?? 0, dest.top ?? 0);
				point = { x: omitX ? 0 : rotated.x, y: omitY ? 0 : rotated.y };
				omitInline = Boolean(omitX);
			}
		}
		if (state.pageWindow) pageView.syncPageWindow(state.pageWindow, state.pageWindow.offsets[index]);
		const activeScale = pageView.pageScale(page);
		const fitRect = dest.type === "FitR";
		const viewWidth = Math.max(1, el.viewerPanel.clientWidth - inlineSpace * 2) / (MM_TO_PX * activeScale);
		const explicitX = point.x > 0 && !omitInline;
		const x = size.width <= viewWidth
			? (size.width - viewWidth) / 2
			: (explicitX ? Math.min(size.width, point.x) : Math.max(0, Math.min(size.width - viewWidth, point.x)));
		const y = Math.max(0, Math.min(size.height, point.y));
		const node = pageView.pageShell(index), shell = node.getBoundingClientRect(), viewer = el.viewerPanel.getBoundingClientRect();
		const group = state.pageLayout > 1 ? pageView.pageGroupSize(index) : null;
		if (group && !fitSinglePageWidth && omitInline && group.width * MM_TO_PX * activeScale + group.gap <= el.viewerPanel.clientWidth - inlineSpace * 2 + 1) {
			el.viewerPanel.scrollLeft = Math.max(0, (el.viewerPanel.scrollWidth - el.viewerPanel.clientWidth) / 2);
		} else {
			const targetLeftSpace = size.width > viewWidth && explicitX && !fitRect ? 0 : inlineSpace;
			el.viewerPanel.scrollLeft += shell.left + node.clientLeft - viewer.left - el.viewerPanel.clientLeft + x * MM_TO_PX * activeScale - targetLeftSpace;
		}
		const targetBlockSpace = pageView.pageBlockSpace();
		const targetRowHeight = state.pageWindow?.rows[pageView.pageRowIndex(state.pageWindow, index)]?.height ?? shell.height;
		const targetTopSpace = y > 0
			? (fitRect ? inlineSpace : 0)
			: (state.fitMode === "height" && !state.continuous
				? Math.max(targetBlockSpace, (el.viewerPanel.clientHeight - targetRowHeight) / 2)
				: targetBlockSpace);
		pageView.scrollViewerBy(shell.top + node.clientTop - viewer.top - el.viewerPanel.clientTop + y * MM_TO_PX * activeScale - targetTopSpace);
		landed = true;
	} catch (err) {
		if (openAction) throw err;
		if (state === navigationState && seq === state.openSeq) showError(err, false);
		return false;
	} finally {
		if (navigationState.pageNavigation === navigation) {
			if (!landed || state !== navigationState || seq !== state.openSeq || index !== state.pageIndex) navigationState.pageNavigation = null;
			else Object.assign(navigation, { top: state.pageWindow ? pageView.pageWindowTop(state.pageWindow) : el.viewerPanel.scrollTop, left: el.viewerPanel.scrollLeft });
		}
		if (manageBusy && !navigationState.exporting && (seq === navigationState.openSeq || !isForegroundDocument(tab))) {
			setBusy(false, "", 0, "", tab);
			if (!openAction && seq === navigationState.openSeq && isForegroundDocument(tab)) scheduleOpenActions();
		}
	}
}

function cancelDocumentTextSelection(tab = documentTab()) {
	for (const [id, request] of wasmRequests) {
		if (request.tab === tab && request.name === "ofdgoPagesText") cancelOperation(id);
	}
}

function syncSelection() {
	const selection = document.getSelection();
	let cleared = false;
	if (state.documentSelection && (!selection.rangeCount || !isDocumentSelection(selection.getRangeAt(0)))) {
		state.documentSelection = null;
		cancelDocumentTextSelection();
		if (state.doc && !document.body.hasAttribute("data-busy")) {
			setStatus(pageStatus(state.pageIndex, state.doc.pageCount));
		}
		cleared = true;
	}
	if (!cleared && state.selectedPages.size === 0) return;
	let unmounted = false;
	for (const index of [...state.selectedPages]) {
		pageView.unmountPage(index);
		if (!state.selectedPages.has(index)) unmounted = true;
	}
	if (cleared || unmounted) pageView.trimPageCache();
}

function isDocumentSelection(range) {
	return range.startContainer === el.svgHost && range.startOffset === 0
		&& range.endContainer === el.svgHost && range.endOffset === el.svgHost.childNodes.length;
}

async function writeTextToClipboard(text) {
	if (navigator.clipboard?.writeText) {
		await navigator.clipboard.writeText(text);
		return true;
	}
	return false;
}

async function selectDocumentText() {
	const selection = document.getSelection();
	if (state.documentSelection && selection.rangeCount && isDocumentSelection(selection.getRangeAt(0))) {
		return;
	}
	const tab = documentTab();
	const target = tab.state;
	const openSeq = target.openSeq;
	const count = target.doc?.pageCount || 0;
	if (!count) return;
	const pageLimit = 2000;
	const totalPages = Math.min(count, pageLimit);
	const truncated = count > pageLimit;
	const chunkSize = 100;
	cancelDocumentTextSelection(tab);
	let resolveText;
	const current = { text: null, copyPending: false, ready: new Promise(resolve => { resolveText = resolve; }), resolveText };
	const active = () => target.documentSelection === current && openSeq === target.openSeq
		&& isForegroundDocument(tab) && selection.rangeCount > 0 && isDocumentSelection(selection.getRangeAt(0));
	target.documentSelection = current;
	const range = document.createRange();
	range.selectNodeContents(el.svgHost);
	selection.removeAllRanges();
	selection.addRange(range);
	setStatus(truncated ? `正在全选前${totalPages}页文字` : "正在全选文字");
	try {
		const parts = [];
		for (let start = 0; start < totalPages; start += chunkSize) {
			const end = Math.min(totalPages - 1, start + chunkSize - 1);
			if (totalPages > chunkSize) setStatus(`正在全选文字 · ${end + 1} / ${totalPages} 页`);
			const chunk = await callTabWASM(tab, "ofdgoPagesText", start, end);
			if (!active()) return;
			if (chunk) parts.push(chunk);
		}
		if (!active()) return;
		current.text = parts.join("\n");
		resolveText(current.text);
		if (current.copyPending) {
			current.copyPending = false;
			if (!current.text) {
				setStatus("暂无文字");
				return;
			}
			try {
				if (await writeTextToClipboard(current.text)) setStatus(truncated ? `已复制前${totalPages}页文字（超出${pageLimit}页上限，全书请导出TXT）` : "已复制全部文字");
				else setStatus("文字已全选，请再按复制");
			} catch {
				setStatus("文字已全选，请再按复制");
			}
			return;
		}
		setStatus(current.text ? truncated ? `已全选前${totalPages}页文字（全书请导出TXT）` : "文字已全选" : "暂无文字");
	} catch (err) {
		if (err.name === "AbortError") return;
		if (active()) {
			target.documentSelection = null;
			selection.removeAllRanges();
			showError(err, false);
		}
	} finally {
		if (current.text === null) resolveText("");
	}
}

function copyEditorSelection(event) {
	const tab = documentTab(), state = tab.state;
	if (!state.editing || !canvasEditor.enabled || !canvasEditor.selected || !editorShortcutTarget(event.target)
		|| !el.viewerPanel.contains(event.target) && !el.editorTools.contains(event.target)
		|| canvasEditor.input || canvasEditor.crop || canvasEditor.drag || document.body.hasAttribute("data-busy") || formDialogOpen()) return false;
	const items = canvasEditor.items().slice().sort((a, b) => a.order - b.order);
	if (tableController.handleCopy(event)) return true;
	const cut = event.type === "cut";
	if (!canEditObject(canvasEditor.selected, "copy") || cut && !canEditObject(canvasEditor.selected, "delete")) {
		event.preventDefault();
		setStatus(cut ? "对象不可剪切" : "对象不可复制");
		return true;
	}
	const index = items[0].index, ids = items.map(item => item.id);
	const clipboard = { tab, token: randomID(), source: `${tab.id}:${documentContentKey(state)}`, page: state.doc.pages[index].id, bounds: selectionBounds(items), x: 0, y: 0, cut };
	if (canvasEditor.nudge) {
		clipboard.bounds.x += canvasEditor.nudge.x;
		clipboard.bounds.y += canvasEditor.nudge.y;
	}
	event.clipboardData.setData(OBJECT_CLIPBOARD_TYPE, clipboard.token);
	event.clipboardData.setData("text/plain", items.map(item => item.text || "").filter(Boolean).join("\n"));
	event.preventDefault();
	state.objectClipboardToken = clipboard.token;
	const previous = workspace.objectClipboard;
	workspace.objectClipboard = clipboard;
	if (previous?.tab) previous.ready.then(() => {
		if (previous.tab && !previous.tab.closed) return callTabWASM(previous.tab, "ofdgoDiscardObjects", previous.token);
	}).catch(() => {});
	const capture = async () => {
		await waitLightEdit(tab);
		if (tab.closed || !state.editing || workspace.objectClipboard !== clipboard || state.objectClipboardToken !== clipboard.token
			|| clipboard.source !== `${tab.id}:${documentContentKey(state)}`
			|| state.doc.pages[index]?.id !== clipboard.page) return false;
		const openSeq = state.openSeq, revision = state.editorInfo.revision;
		await callTabWASM(tab, "ofdgoCaptureObjects", index, ids, clipboard.token);
		clipboard.cut = false;
		if (cut && isForegroundDocument(tab) && openSeq === state.openSeq && revision === state.editorInfo?.revision && index === state.pageIndex
			&& state.objectClipboardToken === clipboard.token && workspace.objectClipboard === clipboard
			&& state.editing && !formDialogOpen() && !canvasEditor.input && !canvasEditor.crop && !canvasEditor.drag && !canvasEditor.nudge && !canvasEditor.nudgeCommit) {
			clipboard.cut = Boolean(await changeDocument("ofdgoDeleteObjects", { index, id: ids, items }));
		}
		return true;
	};
	clipboard.ready = Promise.resolve(canvasEditor.nudge ? canvasEditor.commitNudge().then(saved => saved ? capture() : false) : capture()).catch(err => {
		if (isForegroundDocument(tab) && state.objectClipboardToken === clipboard.token) showError(err, false);
		return false;
	});
	return true;
}

async function prepareObjectClipboard(clipboard, owner = documentTab()) {
	if (!await clipboard.ready) return false;
	if (clipboard.data) return true;
	if (!clipboard.portable) {
		const tab = clipboard.tab;
		clipboard.portable = callTabWASM(tab, "ofdgoExportObjects", clipboard.token).then(result => {
			clipboard.data = result.bytes;
			return true;
		}, err => {
			clipboard.portable = null;
			if (workspace.objectClipboard === clipboard && isForegroundDocument(owner)) showError(err, false);
			return false;
		});
	}
	return clipboard.portable;
}

function visiblePageBounds(index) {
	const page = state.doc.pages[index], surface = pageView.pageShell(index)?.querySelector(".page-surface");
	const full = { x: 0, y: 0, width: page.width, height: page.height };
	if (!surface) return full;
	const rect = surface.getBoundingClientRect(), view = el.viewerPanel.getBoundingClientRect();
	const left = Math.max(rect.left, view.left), top = Math.max(rect.top, view.top);
	const right = Math.min(rect.right, view.left + el.viewerPanel.clientWidth), bottom = Math.min(rect.bottom, view.top + el.viewerPanel.clientHeight);
	if (right <= left || bottom <= top) return full;
	const a = pagePoint(left, top, rect, page, state.rotation), b = pagePoint(right, bottom, rect, page, state.rotation);
	return { x: Math.min(a.x, b.x), y: Math.min(a.y, b.y), width: Math.abs(a.x - b.x), height: Math.abs(a.y - b.y) };
}

async function pasteEditorContent(event) {
	const tab = documentTab(), state = tab.state;
	if (!state.editing || !editorShortcutTarget(event.target) || formDialogOpen()) return;
	event.preventDefault();
	const token = event.clipboardData.getData(OBJECT_CLIPBOARD_TYPE);
	const files = Array.from(event.clipboardData.files);
	const html = event.clipboardData.getData("text/html");
	const plain = event.clipboardData.getData("text/plain");
	const value = plain.replace(/\r\n?/g, "\n").replace(/\t/g, "    ");
	if ((canvasEditor.nudge || canvasEditor.nudgeCommit) && !await canvasEditor.commitNudge()) return;
	if (!isForegroundDocument(tab) || document.body.hasAttribute("data-busy") || canvasEditor.input || canvasEditor.crop || canvasEditor.drag) return;
	if (!token && !files.length && tableController.handlePaste({ html, plain }, event)) return;
	const index = state.pageIndex, page = state.doc.pages[index];
	if (token) {
		const clipboard = workspace.objectClipboard;
		if (!clipboard || token !== clipboard.token) {
			setStatus("复制内容已失效，请重新复制");
			return;
		}
		const sessionSeq = state.sessionSeq, identity = documentContentKey(state);
		const local = state.objectClipboardToken === clipboard.token;
		if (!await (local ? clipboard.ready : prepareObjectClipboard(clipboard, tab)) || !isForegroundDocument(tab) || sessionSeq !== state.sessionSeq || index !== state.pageIndex || workspace.objectClipboard !== clipboard) return;
		if (identity !== documentContentKey(state) || local && state.objectClipboardToken !== clipboard.token) return;
		if (!state.editing || formDialogOpen() || document.body.hasAttribute("data-busy") || canvasEditor.input || canvasEditor.crop || canvasEditor.drag || canvasEditor.nudge || canvasEditor.nudgeCommit) return;
		if (!pageCan("insert")) return;
		const visible = visiblePageBounds(index), bounds = clipboard.bounds;
		const target = `${tab.id}:${documentContentKey(state)}`;
		const offset = (clipboard.target || clipboard.source) === target && (clipboard.targetPage || clipboard.page) === page.id ? { x: clipboard.x + (clipboard.cut ? 0 : 3), y: clipboard.y + (clipboard.cut ? 0 : 3) } : { x: 0, y: 0 };
		for (const [axis, size] of [["x", "width"], ["y", "height"]]) {
			const position = bounds[axis] + offset[axis];
			if (position < visible[axis] || position + bounds[size] > visible[axis] + visible[size]) {
				const margin = Math.min(20, visible[size] / 10);
				offset[axis] = Math.max(visible[axis] + margin, Math.min(position, visible[axis] + visible[size] - margin - bounds[size])) - bounds[axis];
			}
		}
		const scopeParent = pasteScopeParent(canvasEditor.selected);
		const pasteArgs = local && scopeParent ? [index, token, offset.x, offset.y, scopeParent] : [index, local ? token : clipboard.data, offset.x, offset.y];
		if (await changeDocument(local ? "ofdgoPasteObjects" : "ofdgoImportObjects", null, ...pasteArgs)) {
			clipboard.target = target;
			clipboard.targetPage = page.id;
			clipboard.x = offset.x;
			clipboard.y = offset.y;
			clipboard.cut = false;
		}
		return;
	}
	if (!pageCan("insert")) return;
	const visible = visiblePageBounds(index), margin = Math.min(20, visible.width / 10);
	const x = visible.x + margin, y = visible.y + Math.min(20, visible.height / 10), width = visible.width - margin * 2;
	if (files.length) {
		if (files.length !== 1) {
			setStatus("一次粘贴一张图片");
			return;
		}
		if (!/^image\/(png|jpeg|bmp|tiff|webp|gif|jxr|jxl|vnd\.ms-photo)$/.test(files[0].type) && !/\.(png|jpe?g|bmp|tiff?|webp|gif|wdp|hdp|jxr|jxl|jb2|jbig2)$/i.test(files[0].name || "")) {
			setStatus("仅支持PNG、JPG、BMP、TIFF、JBIG2、JPEG XR、JPEG XL、WebP、GIF图片");
			return;
		}
		const step = state.imagePastePage === page.id ? state.imagePasteStep || 0 : 0;
		const offset = (step % 10) * 4;
		const maxX = Math.max(0, page.width - Math.min(width, page.width));
		const maxY = Math.max(0, page.height - Math.min(40, page.height / 2));
		const px = Math.max(0, Math.min(maxX, x + offset));
		const py = Math.max(0, Math.min(maxY, y + offset));
		const pw = Math.max(1, Math.min(width, page.width - px));
		if (await changeDocument("ofdgoInsertImage", null, index, normalizeImageBytes(files[0]), px, py, pw)) {
			state.imagePastePage = page.id;
			state.imagePasteStep = step + 1;
		}
		return;
	}
	if (!value.trim()) return;
	let font = state.textFonts[Number(fontPicker.value)];
	if (!font || font.disabled) {
		const openSeq = state.openSeq;
		if (!state.textFontInitialized) await initializeTextFont(tab);
		if (!state.textFonts.length) {
			await requestLocalFontsBeforeOpen();
			updateTextFonts(canvasEditor.selected, true);
		}
		if (!isForegroundDocument(tab) || openSeq !== state.openSeq || !state.editing || document.body.hasAttribute("data-busy")) return;
		font = state.textDefaults.fontChoice || state.textFonts[Number(fontPicker.value)];
	}
	if (!font || font.disabled) {
		setStatus("尚未添加字体");
		el.textFont.focus();
		return;
	}
	const style = canvasEditor.selected?.items ? state.textDefaults : currentTextStyle();
	const data = readTextFont(font);
	await changeDocument("ofdgoInsertText", null, index, value, data, x, y, style.size, style.color,
		width, style.wrap, style.align || "left", style.paragraphHeight || 0, style.letterSpacing || 0, ...textIndents(style));
}

function projectRangeRect(rect, rotation) {
	const rot = ((rotation % 360) + 360) % 360;
	if (rot === 90) return { blockStart: -rect.right, blockEnd: -rect.left, inlineStart: rect.top, inlineEnd: rect.bottom };
	if (rot === 180) return { blockStart: -rect.bottom, blockEnd: -rect.top, inlineStart: -rect.right, inlineEnd: -rect.left };
	if (rot === 270) return { blockStart: rect.left, blockEnd: rect.right, inlineStart: -rect.bottom, inlineEnd: -rect.top };
	return { blockStart: rect.top, blockEnd: rect.bottom, inlineStart: rect.left, inlineEnd: rect.right };
}

function extractPageRangeText(container, range) {
	const fragments = [];
	const rotation = state.rotation || 0;
	const pushFragment = (part, text, fallback) => {
		if (!text) return;
		const rects = [...part.getClientRects()].filter(rect => rect.width > 0 || rect.height > 0);
		let rect;
		if (rects.length) {
			let left = Infinity, top = Infinity, right = -Infinity, bottom = -Infinity;
			for (const item of rects) {
				if (item.left < left) left = item.left;
				if (item.top < top) top = item.top;
				if (item.right > right) right = item.right;
				if (item.bottom > bottom) bottom = item.bottom;
			}
			rect = { left, top, right, bottom };
		} else {
			rect = fallback.getBoundingClientRect();
		}
		const box = projectRangeRect(rect, rotation);
		fragments.push({ text, ...box, height: Math.max(1, box.blockEnd - box.blockStart) });
	};
	const pushTextNode = (node, start, end, fallback) => {
		const value = node.nodeValue || "";
		let pos = start;
		while (pos < end) {
			const nl = value.indexOf("\n", pos);
			const segEnd = nl >= 0 && nl < end ? nl : end;
			if (segEnd > pos) {
				const seg = document.createRange();
				seg.setStart(node, pos);
				seg.setEnd(node, segEnd);
				pushFragment(seg, value.slice(pos, segEnd), fallback);
			}
			if (nl < 0 || nl >= end) break;
			pos = nl + 1;
		}
	};
	for (const run of container.querySelectorAll(".text-run")) {
		if (!range.intersectsNode(run)) continue;
		const runBounds = document.createRange();
		runBounds.selectNodeContents(run);
		if (range.compareBoundaryPoints(Range.END_TO_START, runBounds) >= 0 || range.compareBoundaryPoints(Range.START_TO_END, runBounds) <= 0) continue;
		const runRange = range.cloneRange();
		if (runRange.compareBoundaryPoints(Range.START_TO_START, runBounds) < 0) runRange.setStart(runBounds.startContainer, runBounds.startOffset);
		if (runRange.compareBoundaryPoints(Range.END_TO_END, runBounds) > 0) runRange.setEnd(runBounds.endContainer, runBounds.endOffset);
		for (const child of run.childNodes) {
			const childRange = document.createRange();
			childRange.selectNodeContents(child);
			if (runRange.compareBoundaryPoints(Range.END_TO_START, childRange) >= 0 || runRange.compareBoundaryPoints(Range.START_TO_END, childRange) <= 0) continue;
			const part = runRange.cloneRange();
			if (part.compareBoundaryPoints(Range.START_TO_START, childRange) < 0) part.setStart(childRange.startContainer, childRange.startOffset);
			if (part.compareBoundaryPoints(Range.END_TO_END, childRange) > 0) part.setEnd(childRange.endContainer, childRange.endOffset);
			if (child.nodeType === 1) {
				const text = part.cloneContents().textContent;
				if (!text) continue;
				if (!text.includes("\n")) {
					pushFragment(part, text, child);
				} else {
					const walker = document.createTreeWalker(child, NodeFilter.SHOW_TEXT);
					for (let node = walker.nextNode(); node; node = walker.nextNode()) {
						const nodeRange = document.createRange();
						nodeRange.selectNodeContents(node);
						if (part.compareBoundaryPoints(Range.END_TO_START, nodeRange) >= 0 || part.compareBoundaryPoints(Range.START_TO_END, nodeRange) <= 0) continue;
						const start = part.startContainer === node ? part.startOffset : 0;
						const end = part.endContainer === node ? part.endOffset : node.length;
						pushTextNode(node, start, end, child);
					}
				}
			} else if (child.nodeType === 3) {
				pushTextNode(child, part.startOffset, part.endOffset, run);
			}
		}
	}
	if (!fragments.length) return "";
	const formatHorizontalLines = list => {
		const ordered = [...list].sort((a, b) => a.blockStart - b.blockStart || a.inlineStart - b.inlineStart);
		const lines = [];
		for (const frag of ordered) {
			const fragCenter = (frag.blockStart + frag.blockEnd) / 2;
			let targetLine = null;
			for (const line of lines) {
				const overlap = Math.min(line.blockEnd, frag.blockEnd) - Math.max(line.blockStart, frag.blockStart);
				const minH = Math.min(line.blockEnd - line.blockStart, frag.blockEnd - frag.blockStart);
				const lineCenter = (line.blockStart + line.blockEnd) / 2;
				if (minH > 0 && overlap >= minH * 0.45 || Math.abs(fragCenter - lineCenter) <= Math.max(minH, 2) * 0.5) {
					targetLine = line;
					break;
				}
			}
			if (targetLine) {
				targetLine.items.push(frag);
				targetLine.blockStart = Math.min(targetLine.blockStart, frag.blockStart);
				targetLine.blockEnd = Math.max(targetLine.blockEnd, frag.blockEnd);
			} else {
				lines.push({ blockStart: frag.blockStart, blockEnd: frag.blockEnd, items: [frag] });
			}
		}
		lines.sort((a, b) => a.blockStart - b.blockStart);
		return lines.map(line => {
			line.items.sort((a, b) => a.inlineStart - b.inlineStart);
			let out = line.items[0].text;
			for (let i = 1; i < line.items.length; i++) {
				const prev = line.items[i - 1], curr = line.items[i];
				const gap = curr.inlineStart - prev.inlineEnd;
				const charH = Math.min(prev.height, curr.height);
				const hasSpace = /\s$/.test(out) || /^\s/.test(curr.text);
				const latinJoin = /[A-Za-z0-9]$/.test(out) && /^[A-Za-z0-9]/.test(curr.text);
				if (!hasSpace && (latinJoin && gap > charH * 0.18 || gap > charH * 0.6)) out += " ";
				out += curr.text;
			}
			return out;
		}).join("\n");
	};
	const heights = fragments.map(frag => frag.height).sort((a, b) => a - b);
	const medianH = heights[heights.length >> 1] || 12;
	let verticalScore = 0, horizontalScore = 0;
	for (const frag of fragments) {
		const w = Math.max(1, frag.inlineEnd - frag.inlineStart);
		const h = frag.height;
		const len = Array.from(frag.text.trim()).length;
		if (len >= 2) {
			if (h > w * 1.6) verticalScore += len;
			else if (w > h * 1.2) horizontalScore += len;
		}
	}
	if (verticalScore === 0 && horizontalScore === 0 && fragments.length >= 3) {
		for (let i = 1; i < fragments.length; i++) {
			const prev = fragments[i - 1], curr = fragments[i];
			const dx = Math.abs((curr.inlineStart + curr.inlineEnd) / 2 - (prev.inlineStart + prev.inlineEnd) / 2);
			const dy = Math.abs((curr.blockStart + curr.blockEnd) / 2 - (prev.blockStart + prev.blockEnd) / 2);
			const minW = Math.min(Math.max(1, prev.inlineEnd - prev.inlineStart), Math.max(1, curr.inlineEnd - curr.inlineStart));
			const minH = Math.min(prev.height, curr.height);
			if (dx <= minW * 0.45 && dy > minH * 0.5 && dy <= minH * 2.5) verticalScore++;
			else if (dy <= minH * 0.45 && dx > minW * 0.5 && dx <= minW * 2.5) horizontalScore++;
		}
	}
	if (verticalScore > horizontalScore * 1.5 && verticalScore >= 2) {
		const ordered = [...fragments].sort((a, b) => b.inlineEnd - a.inlineEnd || a.blockStart - b.blockStart);
		const columns = [];
		for (const frag of ordered) {
			const fragCenter = (frag.inlineStart + frag.inlineEnd) / 2;
			const fragW = Math.max(1, frag.inlineEnd - frag.inlineStart);
			let targetCol = null;
			for (const col of columns) {
				const overlap = Math.min(col.inlineEnd, frag.inlineEnd) - Math.max(col.inlineStart, frag.inlineStart);
				const minW = Math.min(col.inlineEnd - col.inlineStart, fragW);
				const colCenter = (col.inlineStart + col.inlineEnd) / 2;
				if (minW > 0 && overlap >= minW * 0.45 || Math.abs(fragCenter - colCenter) <= Math.max(minW, 2) * 0.5) {
					targetCol = col;
					break;
				}
			}
			if (targetCol) {
				targetCol.items.push(frag);
				targetCol.inlineStart = Math.min(targetCol.inlineStart, frag.inlineStart);
				targetCol.inlineEnd = Math.max(targetCol.inlineEnd, frag.inlineEnd);
			} else {
				columns.push({ inlineStart: frag.inlineStart, inlineEnd: frag.inlineEnd, items: [frag] });
			}
		}
		columns.sort((a, b) => b.inlineEnd - a.inlineEnd);
		return columns.map(col => {
			col.items.sort((a, b) => a.blockStart - b.blockStart);
			let out = col.items[0].text;
			for (let i = 1; i < col.items.length; i++) {
				const prev = col.items[i - 1], curr = col.items[i];
				const gap = curr.blockStart - prev.blockEnd;
				const charW = Math.min(Math.max(1, prev.inlineEnd - prev.inlineStart), Math.max(1, curr.inlineEnd - curr.inlineStart));
				const hasSpace = /\s$/.test(out) || /^\s/.test(curr.text);
				if (!hasSpace && gap > charW * 0.6) out += " ";
				out += curr.text;
			}
			return out;
		}).join("\n");
	}
	const extractColumns = (list, depth = 0) => {
		if (depth >= 3 || list.length < 4) return formatHorizontalLines(list);
		let minX = Infinity, maxX = -Infinity;
		for (const frag of list) {
			if (frag.inlineStart < minX) minX = frag.inlineStart;
			if (frag.inlineEnd > maxX) maxX = frag.inlineEnd;
		}
		const spanW = maxX - minX;
		if (spanW < medianH * 12) return formatHorizontalLines(list);
		const intervals = list.map(frag => [frag.inlineStart, frag.inlineEnd]).sort((a, b) => a[0] - b[0]);
		const merged = [intervals[0].slice()];
		for (let i = 1; i < intervals.length; i++) {
			const last = merged[merged.length - 1];
			if (intervals[i][0] <= last[1]) last[1] = Math.max(last[1], intervals[i][1]);
			else merged.push(intervals[i].slice());
		}
		let bestGap = null;
		const minGap = Math.max(medianH * 1.4, spanW * 0.03);
		for (let i = 1; i < merged.length; i++) {
			const gapStart = merged[i - 1][1], gapEnd = merged[i][0];
			const gapWidth = gapEnd - gapStart;
			if (gapWidth < minGap) continue;
			const leftW = gapStart - minX, rightW = maxX - gapEnd;
			if (leftW < medianH * 6 || rightW < medianH * 6) continue;
			if (!bestGap || gapWidth > bestGap.width) bestGap = { split: (gapStart + gapEnd) / 2, width: gapWidth };
		}
		if (bestGap) {
			const left = list.filter(frag => frag.inlineEnd <= bestGap.split);
			const right = list.filter(frag => frag.inlineStart >= bestGap.split);
			if (left.length >= 2 && right.length >= 2) {
				return [extractColumns(left, depth + 1), extractColumns(right, depth + 1)].filter(Boolean).join("\n");
			}
		}
		return formatHorizontalLines(list);
	};
	return extractColumns(fragments);
}

function extractRangeText(container, range) {
	if (container === el.svgHost) {
		const pages = [];
		for (const shell of container.querySelectorAll(".page-shell")) {
			if (!range.intersectsNode(shell)) continue;
			const pageText = extractPageRangeText(shell, range);
			if (pageText) pages.push(pageText);
		}
		return pages.join("\n");
	}
	return extractPageRangeText(container, range);
}

function rangePageShell(node) {
	return (node?.nodeType === 1 ? node : node?.parentElement)?.closest?.(".page-shell") || null;
}

function writeClipboardPromise(textPromise) {
	if (typeof ClipboardItem === "function" && navigator.clipboard?.write) {
		const blobPromise = Promise.resolve(textPromise).then(text => {
			if (!text) throw new Error("empty");
			return new Blob([text], { type: "text/plain" });
		});
		return navigator.clipboard.write([new ClipboardItem({ "text/plain": blobPromise })]).then(() => true, () => false);
	}
	return null;
}

async function copyCrossPageText(tab, openSeq, headText, middleStart, middleEnd, tailText) {
	setStatus("正在提取跨页文字");
	const textPromise = callTabWASM(tab, "ofdgoPagesText", middleStart, middleEnd).then(middleText => {
		if (tab.closed || openSeq !== tab.state.openSeq) return "";
		return [headText, middleText, tailText].filter(Boolean).join("\n");
	});
	const directWrite = writeClipboardPromise(textPromise);
	try {
		const fullText = await textPromise;
		if (tab.closed || openSeq !== tab.state.openSeq) return;
		if (!fullText) {
			if (isForegroundDocument(tab)) setStatus(pageStatus(tab.state.pageIndex, tab.state.doc?.pageCount || 0));
			return;
		}
		const copied = directWrite ? await directWrite : await writeTextToClipboard(fullText);
		if (copied) {
			if (isForegroundDocument(tab)) setStatus("已复制所选文字");
		} else if (directWrite && await writeTextToClipboard(fullText)) {
			if (isForegroundDocument(tab)) setStatus("已复制所选文字");
		} else if (isForegroundDocument(tab)) {
			showError(new Error("当前环境无法自动写入跨页剪贴板，请允许剪贴板权限或分段复制"), false);
		}
	} catch (err) {
		if (err.name !== "AbortError" && isForegroundDocument(tab) && openSeq === tab.state.openSeq) showError(err, false);
	}
}

function copySelection(event) {
	if (sealPreview) return;
	if (!editorShortcutTarget(event.target)) {
		return;
	}
	const selection = document.getSelection();
	if (selection.isCollapsed && copyEditorSelection(event)) return;
	if (selection.isCollapsed || !selection.rangeCount) {
		return;
	}
	const range = selection.getRangeAt(0);
	if (state.documentSelection && isDocumentSelection(range)) {
		event.preventDefault();
		if (state.documentSelection.text === null) {
			const current = state.documentSelection;
			const directWrite = current.ready ? writeClipboardPromise(current.ready) : null;
			if (directWrite) {
				setStatus("正在提取文字，完成后自动复制");
				directWrite.then(ok => {
					if (state.documentSelection === current && current.text) {
						setStatus(ok ? "已复制全部文字" : "文字已全选，请再按复制");
					}
				});
			} else {
				current.copyPending = true;
				setStatus("正在提取文字，完成后自动复制");
			}
		} else {
			event.clipboardData.setData("text/plain", state.documentSelection.text);
		}
		return;
	}
	if (!el.svgHost.contains(range.startContainer) || !el.svgHost.contains(range.endContainer)) {
		return;
	}
	const startShell = rangePageShell(range.startContainer);
	const endShell = rangePageShell(range.endContainer);
	const startPage = startShell ? Number(startShell.dataset.pageIndex) : -1;
	const endPage = endShell ? Number(endShell.dataset.pageIndex) : -1;
	const hasUnrenderedMiddle = startPage >= 0 && endPage > startPage + 1 && (() => {
		for (let page = startPage + 1; page < endPage; page++) {
			const shell = pageView.pageShell(page);
			if (!shell || !shell.classList.contains("rendered") || shell.dataset.textPending === "1") return true;
		}
		return false;
	})();
	if (hasUnrenderedMiddle) {
		const headText = extractRangeText(startShell, range);
		const tailText = extractRangeText(endShell, range);
		event.preventDefault();
		if (!navigator.clipboard?.writeText && !navigator.clipboard?.write) {
			showError(new Error("当前环境无法自动写入跨页剪贴板，请允许剪贴板权限或分段复制"), false);
			return;
		}
		copyCrossPageText(documentTab(), state.openSeq, headText, startPage + 1, endPage - 1, tailText);
		return;
	}
	const text = extractRangeText(el.svgHost, range);
	if (!text) {
		return;
	}
	event.clipboardData.setData("text/plain", text);
	event.preventDefault();
}

async function focusSearch(direction = 0) {
	const tab = documentTab();
	if (hasPendingCanvasEdit() && (!await commitPendingEdit(tab) || formDialogOpen())) return;
	if (!isForegroundDocument(tab) || document.body.hasAttribute("data-busy") || formDialogOpen()) return;
	if (direction && state.searchMatches.length) return selectSearchMatch((direction < 0 ? Math.max(0, state.searchIndex) : state.searchIndex) + direction);
	if (!state.showPages) {
		toggleSidebar("pages");
	}
	showNavigation(el.searchTab);
	el.searchInput.focus({ preventScroll: true });
	el.searchInput.select();
}

function showNavigation(selected) {
	if (selected !== el.annotationsTab) cancelAnnotationSummary(documentTab());
	for (const [tab, panel] of [[el.pagesTab, el.pageList], [el.outlinesTab, el.outlineList], [el.annotationsTab, el.annotationsPanel], [el.searchTab, el.searchPanel]]) {
		if (tab.getAttribute("data-selected") === "true" && tab !== selected) {
			const currentTop = tab === el.outlinesTab ? outlineVirtualHost.scrollTop : el.navigationContent.scrollTop;
			state.navigationScroll.set(tab, currentTop);
			if (tab === el.outlinesTab && state.outlineView) state.outlineView.top = currentTop;
		}
		const active = tab === selected;
		panel.hidden = !active;
		tab.setAttribute("data-selected", String(active));
		tab.tabIndex = active ? 0 : -1;
	}
	el.navigationContent.classList.toggle("is-full-panel", selected === el.outlinesTab || selected === el.searchTab || selected === el.annotationsTab);
	el.pageSelectionTools.hidden = !state.editing || !state.pageMultiSelect || selected !== el.pagesTab;
	el.navigationContent.scrollTop = selected === el.outlinesTab ? 0 : (state.navigationScroll.get(selected) || 0);
	if (selected === el.pagesTab) {
		pageView.syncThumbnailWindow();
		if (state.doc) pageView.revealThumbnail(state.pageIndex);
	}
	if (selected === el.outlinesTab) {
		const savedTop = state.navigationScroll.get(el.outlinesTab) ?? state.outlineView?.top ?? 0;
		if (state.outlineView) state.outlineView.top = savedTop;
		if (state.outlinesDirty) {
			mountOutlines();
		} else {
			outlineVirtualHost.scrollTop = savedTop;
			outlineList.measure();
		}
	}
	if (selected === el.annotationsTab) loadAnnotationSummary();
}

function cancelAnnotationSummary(tab) {
	for (const [id, request] of wasmRequests) {
		if (request.tab === tab && request.name === "ofdgoAnnotationInfos" && !request.canceled) {
			tab.state.annotationSummary = null;
			cancelOperation(id);
		}
	}
}

async function loadAnnotationSummary() {
	const tab = documentTab(), state = tab.state;
	if (!state.doc || !state.ready) return;
	const scope = documentContentKey(state);
	if (state.annotationFilter.scope !== scope) {
		state.annotationFilter = {scope, query: "", kind: ""};
		el.annotationsKind.replaceChildren(new Option("全部", ""));
	}
	el.annotationsFilter.value = state.annotationFilter.query;
	const seq = state.openSeq;
	if (state.annotationSummary?.seq === seq) { renderAnnotationSummary(true); return; }
	cancelAnnotationSummary(tab);
	if (!state.editing && state.doc.hasAnnotations === false) {
		state.annotationSummary = {seq, items: [], search: [], loading: false};
		renderAnnotationSummary(true);
		return;
	}
	const summary = {seq, items: [], search: [], loading: true};
	state.annotationSummary = summary;
	annotationList.set(null);
	el.annotationsStatus.textContent = "正在读取注解";
	try {
		const appendItems = items => {
			for (const item of items || []) {
				summary.items.push(item);
				summary.search.push({item, kind: annotationKind(item), text: `${item.remark || ""}\n${item.creator || ""}\n${item.id}`.toLocaleLowerCase()});
			}
		};
		if (nativeHost) {
			const items = await callTabWASM(tab, "ofdgoAnnotationInfos", wasmCallOptions({ priority: 7, background: true }));
			if (tab.closed || seq !== state.openSeq || state.annotationSummary !== summary) return;
			appendItems(items);
		} else {
			const batchSize = 256;
			for (let page = 0; page < state.doc.pageCount; page += batchSize) {
				const items = await callTabWASM(tab, "ofdgoAnnotationInfos", page, Math.min(batchSize, state.doc.pageCount - page), wasmCallOptions({ priority: 7, background: true }));
				if (tab.closed || seq !== state.openSeq || state.annotationSummary !== summary) return;
				appendItems(items);
				if (isForegroundDocument(tab) && items?.length) renderAnnotationSummary();
			}
		}
		summary.loading = false;
		if (isForegroundDocument(tab)) renderAnnotationSummary(true);
	} catch (error) {
		if (seq === state.openSeq && state.annotationSummary === summary) {
			state.annotationSummary = null;
			if (isForegroundDocument(tab)) el.annotationsStatus.textContent = error.name === "AbortError" ? "" : error.message;
		}
	}
}

function annotationKind(annotation) {
	return annotation.type === "Path" && annotation.subtype === "Link" ? "Link" : annotation.type;
}

function renderAnnotationSummary(reset = false) {
	const summary = state.annotationSummary;
	if (!summary || summary.seq !== state.openSeq) return;
	const labels = {Path: "批注", Highlight: "高亮", Stamp: "印章", Watermark: "水印", Link: "链接"};
	if (reset && !summary.loading) {
		el.annotationsKind.replaceChildren(new Option("全部", ""), ...[...new Set(summary.items.map(annotationKind))].map(type => new Option(labels[type] || type, type)));
		if (![...el.annotationsKind.options].some(option => option.value === state.annotationFilter.kind)) state.annotationFilter.kind = "";
		el.annotationsKind.value = state.annotationFilter.kind;
	}
	const query = state.annotationFilter.query.trim().toLocaleLowerCase();
	const kind = state.annotationFilter.kind;
	const previous = summary.view;
	if (previous?.query !== query || previous?.kind !== kind || previous?.editing !== state.editing) {
		summary.view = {items: [], query, kind, count: 0, editing: state.editing, top: state.annotationFilter.top || 0};
	}
	const view = summary.view;
	for (let index = view.count; index < summary.search.length; index++) {
		const entry = summary.search[index];
		if ((!kind || entry.kind === kind) && entry.text.includes(query)) view.items.push(entry.item);
	}
	view.count = summary.search.length;
	const items = summary.view.items;
	el.annotationsStatus.textContent = summary.items.length ? `${items.length} / ${summary.items.length}` : summary.loading ? "正在读取注解" : "";
	annotationList.set(summary.view);
}

function createAnnotationRow(item) {
	const tab = documentTab(), summary = state.annotationSummary;
	const labels = {Path: "批注", Highlight: "高亮", Stamp: "印章", Watermark: "水印", Link: "链接"};
	const row = document.createElement("div");
	row.className = "annotation-summary";
	const focus = () => { if (isForegroundDocument(tab)) focusPageRegion(item, "注解", "center"); };
	const head = document.createElement("div");
	head.className = "annotation-summary-head";
	const heading = document.createElement("button");
	heading.type = "button";
	heading.className = "annotation-summary-heading";
	heading.textContent = `第${item.page}页 · ${labels[annotationKind(item)] || item.type}${item.visible ? "" : " · 隐藏"}`;
	heading.addEventListener("click", focus);
	head.append(heading);
	if (state.editing) {
		const edit = document.createElement("button");
		edit.type = "button";
		edit.className = "annotation-summary-edit";
		edit.textContent = "修改";
		edit.addEventListener("click", async () => {
			if (!isForegroundDocument(tab) || !state.editing || document.body.hasAttribute("data-busy") || summary !== state.annotationSummary) return;
			if (hasPendingCanvasEdit() && !await commitPendingEdit(tab, { requireEditing: true })) return;
			if (!isForegroundDocument(tab) || !state.editing || document.body.hasAttribute("data-busy") || summary !== state.annotationSummary) return;
			editAnnotationDetails({...item, id: `annotation:${item.id}`, index: item.page - 1, type: "Annotation", fromSummary: true});
		});
		head.append(edit);
	}
	const target = document.createElement("button");
	target.type = "button";
	target.className = "annotation-summary-target";
	target.textContent = item.remark || item.id;
	target.addEventListener("click", focus);
	row.append(head, target);
	appendInfoLine(row, "作者", item.creator);
	appendInfoLine(row, "时间", formatDocumentTime(item.lastModDate));
	return row;
}

function countOutlineNodes(outlines, limit = 200) {
	let count = 0;
	const stack = [...outlines];
	while (stack.length && count <= limit) {
		const item = stack.pop();
		count++;
		if (item.children?.length) {
			for (let i = 0; i < item.children.length; i++) stack.push(item.children[i]);
		}
	}
	return count;
}

function mountOutlines() {
	state.outlinesDirty = false;
	const outlines = state.doc?.outlines || [];
	const savedTop = el.outlineList.hidden
		? (state.navigationScroll.get(el.outlinesTab) ?? state.outlineView?.top ?? 0)
		: (outlineVirtualHost.scrollTop || state.navigationScroll.get(el.outlinesTab) || state.outlineView?.top || 0);
	outlineList.set(null);
	if (state.outlineView) state.outlineView.top = savedTop;
	state.navigationScroll.set(el.outlinesTab, savedTop);
	el.outlineList.replaceChildren();
	if (state.editing) {
		const tools = document.createElement("div");
		tools.className = "outline-tools";
		for (const [action, label] of [["add", "新增"], ["update", "修改"], ["move", "移动"], ["delete", "删除"]]) {
			const button = document.createElement("button");
			button.className = "button";
			button.type = "button";
			button.textContent = label;
			button.dataset.outlineAction = action;
			button.disabled = action !== "add" && !state.outlineSelection?.length;
			editorClick(button, () => openOutlinePanel(action));
			tools.append(button);
		}
		el.outlineList.append(tools);
	}
	if (outlines.length > 0) {
		const collapseDeep = countOutlineNodes(outlines, 200) > 200;
		el.outlineList.append(createOutlineList(outlines, [], collapseDeep));
		outlineVirtualHost.scrollTop = savedTop;
		outlineList.measure();
	} else {
		state.outlineView = null;
	}
}

function renderOutlines(reset = true) {
	const selected = !reset && [el.pagesTab, el.outlinesTab, el.annotationsTab, el.searchTab].find(tab => tab.getAttribute("data-selected") === "true");
	const scrollTop = reset ? 0 : (selected === el.outlinesTab ? outlineVirtualHost.scrollTop : el.navigationContent.scrollTop);
	if (reset) {
		state.navigationScroll.clear();
		state.outlineExpanded.clear();
		state.outlineSelection = null;
		state.outlineView = null;
	} else if (selected) {
		state.navigationScroll.set(selected, scrollTop);
		if (selected === el.outlinesTab && state.outlineView) state.outlineView.top = scrollTop;
	}
	const savedOutlineTop = reset ? 0 : (state.navigationScroll.get(el.outlinesTab) ?? state.outlineView?.top ?? 0);
	const outlines = state.doc?.outlines || [];
	el.pageListTitle.hidden = Boolean(state.doc);
	el.navigationTabs.hidden = !state.doc;
	el.outlinesTab.hidden = outlines.length === 0 && !state.editing;
	outlineList.set(null);
	if (!reset && state.outlineView) state.outlineView.top = savedOutlineTop;
	el.outlineList.replaceChildren();
	state.outlinesDirty = true;
	const target = selected && !selected.hidden ? selected : el.pagesTab;
	if (target === el.outlinesTab) mountOutlines();
	if (target !== el.outlinesTab) el.navigationContent.scrollTop = scrollTop;
	showNavigation(target);
}

function cancelSearchRequests(tab = documentTab()) {
	for (const [id, request] of wasmRequests) {
		if (request.tab === tab && ["ofdgoSearchPage", "ofdgoSearchPages"].includes(request.name)) cancelOperation(id);
	}
}

function searchOptionKey(opts = state.searchOptions) {
	return JSON.stringify([Boolean(opts?.caseSensitive), Boolean(opts?.wholeWord), Boolean(opts?.regex), Boolean(opts?.crossLine)]);
}

function rebuildSearchMatchMap(target = state) {
	const map = new Map();
	for (const match of target.searchMatches) {
		let list = map.get(match.page);
		if (!list) {
			list = [];
			map.set(match.page, list);
		}
		list.push(match);
	}
	target.searchMatchMap = map;
}

function appendSearchMatch(target, match) {
	target.searchMatches.push(match);
	if (!target.searchMatchMap) target.searchMatchMap = new Map();
	let list = target.searchMatchMap.get(match.page);
	if (!list) {
		list = [];
		target.searchMatchMap.set(match.page, list);
	}
	list.push(match);
}

function isSearchPageScanned(target, page) {
	const pageCount = target.doc?.pageCount || 0;
	if (!pageCount || target.searchScanned <= 0) return false;
	if (target.searchScanned >= pageCount) return true;
	const offset = (page - (target.searchStartPage || 0) + pageCount) % pageCount;
	return offset < target.searchScanned;
}

function updateSearchActionButton() {
	if (el.searchSubmit) el.searchSubmit.textContent = state.searchRunning ? "停止" : "搜索";
}

function stopSearch() {
	if (!state.searchRunning) return;
	state.searchController?.abort();
	state.searchController = null;
	cancelSearchRequests();
	state.searchSeq += 1;
	state.searchRunning = false;
	state.searchPaused = false;
	el.searchStatus.textContent = state.searchMatches.length ? "搜索已停止" : "已停止搜索";
	updateSearchActionButton();
	updateSearchReplaceControls();
}

function resetSearch(clearInput = true) {
	state.searchController?.abort();
	state.searchController = null;
	cancelSearchRequests();
	state.searchTruncated = false;
	state.searchRunning = false;
	state.searchStartPage = 0;
	state.searchScanned = 0;
	state.searchCompleted = false;
	state.searchPaused = false;
	state.searchSeq += 1;
	state.searchQuery = "";
	state.searchOptionKey = "";
	state.searchMatches = [];
	state.searchMatchMap = new Map();
	state.searchIndex = -1;
	state.searchResultPage = 0;
	if (clearInput) {
		el.searchInput.value = "";
		el.replaceInput.value = "";
	}
	el.searchStatus.textContent = "";
	el.searchResults.replaceChildren();
	el.searchPager.hidden = true;
	updateSearchActionButton();
	updateSearchCount();
	clearSearchHighlights();
}

function syncSearchOptionButtons() {
	const opts = state.searchOptions || {};
	el.searchCase.dataset.pressed = String(Boolean(opts.caseSensitive));
	el.searchWord.dataset.pressed = String(Boolean(opts.wholeWord));
	el.searchRegex.dataset.pressed = String(Boolean(opts.regex));
	el.searchCrossLine.dataset.pressed = String(Boolean(opts.crossLine));
}

function updateSearchReplaceControls() {
	const canEdit = Boolean(state.editing && state.ready && !state.exporting);
	el.searchReplacePanel.hidden = !state.editing;
	el.replaceInput.disabled = !canEdit;
	const query = el.searchInput.value;
	const matched = query.length > 0 && query === state.searchQuery && state.searchOptionKey === searchOptionKey(state.searchOptions);
	const completed = matched && !state.searchRunning && (state.searchCompleted || state.searchTruncated);
	const hasMatch = state.searchIndex >= 0 && state.searchIndex < state.searchMatches.length;
	el.replaceOneButton.disabled = !canEdit || !hasMatch || state.searchRunning;
	el.replaceAllButton.disabled = !canEdit || !completed || state.searchMatches.length === 0;
	el.redactSearchButton.disabled = !canEdit || !completed || state.searchMatches.length === 0;
}

async function replaceCurrentSearchMatch() {
	const tab = documentTab();
	if (!state.editing || !state.ready || isDocumentBusy(tab)) return;
	const match = state.searchMatches[state.searchIndex];
	if (!match) return;
	if (hasPendingCanvasEdit() && !await commitPendingEdit(tab)) return;
	if (!isForegroundDocument(tab) || !state.editing || isDocumentBusy(tab)) return;
	const query = state.searchQuery.length > 0 ? state.searchQuery : el.searchInput.value;
	const replacement = el.replaceInput.value;
	const opts = { ...(state.searchOptions || {}) };
	const payload = JSON.stringify({ id: match.id, run: match.run, start: match.start, end: match.end, before: match.before, text: match.text, after: match.after, parts: match.parts || [] });
	const prevIndex = state.searchIndex;
	const matchPage = match.page;
	const lastPart = match.parts?.length ? match.parts.at(-1) : null;
	const anchorRun = lastPart?.run ?? match.run ?? 0;
	const anchorEnd = lastPart
		? (match.parts.length === 1 ? (lastPart.start ?? 0) + replacement.length : (lastPart.end ?? 0))
		: (match.start ?? 0) + replacement.length;
	const anchorID = lastPart?.id ?? match.id ?? "";
	const pageCount = state.doc?.pageCount || 0;
	const startPage = state.searchStartPage || 0;
	const orderOf = p => pageCount > 0 ? (p - startPage + pageCount) % pageCount : p;
	const anchorPageOrder = orderOf(matchPage);
	const saved = await changeDocument("ofdgoReplaceTextMatch", null, matchPage, payload, query, replacement, opts);
	if (!saved || !isForegroundDocument(tab)) return;
	if (state.searchRefreshPromise) await state.searchRefreshPromise;
	else if (state.searchQuery === query && !state.searchTruncated && !state.searchRunning) await refreshSearchPages([matchPage], state.openSeq);
	else {
		resetSearch(false);
		await searchDocument();
	}
	if (isForegroundDocument(tab) && state.searchMatches.length) {
		const updatedPageMatches = state.searchMatchMap?.get(matchPage) || [];
		let nextIndex = -1;
		for (const candidate of updatedPageMatches) {
			const candRun = candidate.parts?.length ? (candidate.parts[0].run ?? candidate.run ?? 0) : (candidate.run ?? 0);
			const candStart = candidate.parts?.length ? (candidate.parts[0].start ?? candidate.start ?? 0) : (candidate.start ?? 0);
			const candID = candidate.parts?.length ? (candidate.parts[0].id ?? candidate.id ?? "") : (candidate.id ?? "");
			const strictlyAfter = candRun > anchorRun
				|| candRun === anchorRun && (!anchorID || !candID || candID === anchorID) && candStart >= anchorEnd;
			if (strictlyAfter) {
				nextIndex = state.searchMatches.indexOf(candidate);
				break;
			}
		}
		if (nextIndex < 0) {
			nextIndex = state.searchMatches.findIndex(candidate => orderOf(candidate.page) > anchorPageOrder);
		}
		if (nextIndex < 0) nextIndex = prevIndex < state.searchMatches.length && !updatedPageMatches.length ? prevIndex : 0;
		await selectSearchMatch(nextIndex >= 0 ? nextIndex : 0);
	}
}

async function replaceAllSearchMatches() {
	const tab = documentTab();
	if (!state.editing || !state.ready || isDocumentBusy(tab) || el.replaceAllButton.disabled) return;
	const query = el.searchInput.value;
	if (!query.length) return;
	if (hasPendingCanvasEdit() && !await commitPendingEdit(tab)) return;
	if (!isForegroundDocument(tab) || !state.editing || isDocumentBusy(tab)) return;
	const replacement = el.replaceInput.value;
	const opts = { ...(state.searchOptions || {}) };
	state.lastReplaceResult = null;
	const saved = await changeDocument("ofdgoReplaceText", null, [], query, replacement, opts);
	if (!saved || !isForegroundDocument(tab)) return;
	const stats = state.lastReplaceResult;
	resetSearch(false);
	if (stats) {
		const msg = stats.skipped ? `已替换 ${stats.replaced} 处，跳过 ${stats.skipped} 处` : `已替换 ${stats.replaced} 处`;
		el.searchStatus.textContent = msg;
		setStatus(msg);
	}
}

async function refreshSearchPages(pages, openSeq) {
	const tab = documentTab(), target = tab.state, query = target.searchQuery;
	if (!query.length || target.searchRunning || target.searchTruncated) { resetSearch(false); return; }
	pages = pages.filter(page => isSearchPageScanned(target, page));
	if (!pages.length) return;
	const seq = ++target.searchSeq;
	const pageCount = target.doc?.pageCount || 0;
	const startPage = target.searchStartPage || 0;
	target.searchRunning = true;
	if (isForegroundDocument(tab)) updateSearchActionButton();
	const previous = target.searchMatches, selected = previous[target.searchIndex];
	if (!target.searchMatchMap) rebuildSearchMatchMap(target);
	const pageSet = new Set(pages);
	try {
		let baseCount = previous.length;
		for (const page of pageSet) baseCount -= target.searchMatchMap.get(page)?.length || 0;
		const opts = { ...(target.searchOptions || {}) };
		const updates = new Map();
		let addedCount = 0;
		let truncated = false;
		for (const page of pageSet) {
			const limit = Math.max(1, SEARCH_MATCH_LIMIT - (baseCount + addedCount) + 1);
			const result = await callTabWASM(tab, "ofdgoSearchPage", page, query, limit, opts);
			if (tab.closed || target.openSeq !== openSeq || target.searchSeq !== seq) return;
			const bucket = [];
			for (const match of result || []) {
				if (baseCount + addedCount >= SEARCH_MATCH_LIMIT) { truncated = true; break; }
				bucket.push({...match, page});
				addedCount++;
			}
			updates.set(page, bucket);
			if (truncated) break;
		}
		for (const page of pageSet) target.searchMatchMap.delete(page);
		for (const [page, bucket] of updates) {
			if (bucket.length) target.searchMatchMap.set(page, bucket);
		}
		const orderOf = pageCount > 0 ? p => (p - startPage + pageCount) % pageCount : p => p;
		const orderedPages = [...target.searchMatchMap.keys()].sort((a, b) => orderOf(a) - orderOf(b));
		const nextMatches = [];
		for (const page of orderedPages) {
			const bucket = target.searchMatchMap.get(page);
			if (bucket?.length) nextMatches.push(...bucket);
		}
		target.searchMatches = nextMatches;
		target.searchTruncated = truncated;
		target.searchCompleted = !truncated && target.searchScanned >= pageCount;
		if (target.searchCompleted || truncated) target.searchPaused = false;
		target.searchIndex = selected && !pageSet.has(selected.page) ? nextMatches.indexOf(selected) : -1;
		if (isForegroundDocument(tab)) {
			el.searchResults.replaceChildren();
			clearSearchHighlights();
			el.searchStatus.textContent = target.searchTruncated ? "已达结果上限" : target.searchCompleted ? nextMatches.length ? "搜索完成" : "暂无结果" : target.searchPaused ? "搜索已暂停" : target.searchScanned > 0 && pageCount > 0 ? `已搜索 ${target.searchScanned} / ${pageCount} 页` : nextMatches.length ? "搜索已停止" : "已停止搜索";
			renderSearchResults();
			for (const shell of el.svgHost.children) renderSearchHighlights(Number(shell.dataset.pageIndex));
		}
	} catch (err) {
		if (err.name !== "AbortError" && target.openSeq === openSeq && target.searchSeq === seq) {
			if (isForegroundDocument(tab)) { el.searchStatus.textContent = "搜索失败"; showError(err, false); }
		}
	} finally {
		if (target.searchSeq === seq) {
			target.searchRunning = false;
			if (isForegroundDocument(tab)) {
				updateSearchActionButton();
				updateSearchReplaceControls();
			}
		}
	}
}

async function searchDocument() {
	const tab = documentTab();
	if (!state.doc || isDocumentBusy(tab)) {
		return;
	}
	if (hasPendingCanvasEdit() && !await commitPendingEdit(tab)) return;
	if (!isForegroundDocument(tab) || !state.doc || isDocumentBusy(tab)) return;
	const query = el.searchInput.value;
	const optionKey = searchOptionKey(state.searchOptions);
	if (query.length > 0 && query === state.searchQuery && state.searchOptionKey === optionKey
		&& (state.searchRunning || state.searchTruncated || state.searchCompleted)) {
		await selectSearchMatch(state.searchIndex + 1);
		return;
	}
	if (query !== state.searchQuery || state.searchOptionKey !== optionKey) resetSearch(false);
	if (!query.length) {
		updateSearchActionButton();
		updateSearchReplaceControls();
		return;
	}
	state.searchQuery = query;
	state.searchOptionKey = optionKey;
	const seq = state.searchSeq;
	const openSeq = state.openSeq;
	const pageCount = state.doc.pageCount;
	const target = state;
	const opts = { ...(target.searchOptions || {}) };
	if (target.searchScanned === 0) {
		target.searchStartPage = Math.max(0, Math.min(pageCount - 1, target.pageIndex || 0));
	}
	target.searchRunning = true;
	target.searchPaused = false;
	target.searchCompleted = false;
	const controller = new AbortController();
	target.searchController?.abort();
	target.searchController = controller;
	updateSearchActionButton();
	updateSearchReplaceControls();
	let autoSelected = false;
	const batchSize = nativeHost
		? (pageCount >= 4000 ? 1024 : pageCount >= 1000 ? 512 : pageCount >= 256 ? 256 : 128)
		: (pageCount >= 256 ? 32 : 16);
	const concurrency = nativeHost ? (pageCount >= 512 && (nativeHost.parallelism || 2) >= 2 ? 2 : 1) : 1;
	const active = () => target === state && seq === target.searchSeq && openSeq === target.openSeq && !controller.signal.aborted;
	let nextOffset = target.searchScanned;
	let nextBatchNo = 0;
	let commitBatchNo = 0;
	const completed = new Map();
	let pendingDirtyPages = new Set();
	let lastFlushTime = 0;
	let flushTimer = 0;
	let fatalError = null;
	const flushUI = (force = false) => {
		if (target !== state || seq !== target.searchSeq || openSeq !== target.openSeq) return;
		const now = performance.now();
		if (!force && now - lastFlushTime < 60) {
			if (!flushTimer) {
				flushTimer = window.setTimeout(() => {
					flushTimer = 0;
					flushUI(true);
				}, 60 - (now - lastFlushTime));
			}
			return;
		}
		if (flushTimer) {
			window.clearTimeout(flushTimer);
			flushTimer = 0;
		}
		lastFlushTime = now;
		el.searchStatus.textContent = `正在搜索文字 · ${target.searchScanned} / ${pageCount} 页`;
		if (pendingDirtyPages.size) {
			renderSearchResults();
			for (const pageIdx of pendingDirtyPages) {
				if (pageView.pageShell(pageIdx)) renderSearchHighlights(pageIdx);
			}
			pendingDirtyPages = new Set();
		}
		if (!autoSelected && target.searchIndex < 0 && target.searchMatches.length && !el.searchPanel.hidden && target.showPages) {
			autoSelected = true;
			selectSearchMatch(0).catch(() => {});
		}
	};
	const commitReady = () => {
		let added = false;
		while (completed.has(commitBatchNo)) {
			const entry = completed.get(commitBatchNo);
			completed.delete(commitBatchNo);
			commitBatchNo += 1;
			target.searchScanned += entry.count;
			if (entry.matches?.length) {
				for (const match of entry.matches) {
					if (target.searchMatches.length === SEARCH_MATCH_LIMIT) {
						target.searchTruncated = true;
						break;
					}
					appendSearchMatch(target, match);
					pendingDirtyPages.add(match.page);
					added = true;
				}
			}
			if (target.searchTruncated) {
				controller.abort();
				break;
			}
		}
		flushUI(added && !autoSelected || target.searchTruncated);
	};
	const runWorker = async () => {
		while (active() && !target.searchTruncated && !fatalError && nextOffset < pageCount) {
			const start = (target.searchStartPage + nextOffset) % pageCount;
			const remaining = pageCount - nextOffset;
			const count = Math.min(batchSize, remaining, pageCount - start);
			const batchNo = nextBatchNo++;
			nextOffset += count;
			const limit = Math.max(1, SEARCH_MATCH_LIMIT - target.searchMatches.length + 1);
			try {
				const matches = await callTabWASM(tab, "ofdgoSearchPages", start, count, query, limit, opts, wasmCallOptions({ signal: controller.signal, priority: 7, background: true }));
				if (!active() && !target.searchTruncated) return;
				if (target !== state || seq !== target.searchSeq || openSeq !== target.openSeq) return;
				if (target.searchTruncated) return;
				completed.set(batchNo, { count, matches });
				commitReady();
			} catch (err) {
				if (err?.name === "AbortError" || controller.signal.aborted || target.searchTruncated) return;
				fatalError = err;
				controller.abort();
				return;
			}
		}
	};
	try {
		await Promise.all(Array.from({ length: concurrency }, () => runWorker()));
		if (flushTimer) {
			window.clearTimeout(flushTimer);
			flushTimer = 0;
		}
		if (fatalError) throw fatalError;
		if (target !== state || seq !== target.searchSeq || openSeq !== target.openSeq) {
			return;
		}
		flushUI(true);
		target.searchCompleted = !target.searchTruncated && target.searchScanned >= pageCount;
		el.searchStatus.textContent = target.searchTruncated ? "已达结果上限" : state.searchMatches.length ? "搜索完成" : "暂无结果";
		for (const shell of el.svgHost.children) renderSearchHighlights(Number(shell.dataset.pageIndex));
		if (!autoSelected && state.searchIndex < 0 && state.searchMatches.length && !el.searchPanel.hidden && state.showPages) {
			await selectSearchMatch(0);
		}
	} catch (err) {
		if (err.name !== "AbortError" && target === state && seq === target.searchSeq && openSeq === target.openSeq) {
			el.searchStatus.textContent = "搜索失败";
			showError(err, false);
		}
	} finally {
		if (flushTimer) {
			window.clearTimeout(flushTimer);
			flushTimer = 0;
		}
		if (target.searchController === controller) target.searchController = null;
		if (target.searchSeq === seq) {
			target.searchRunning = false;
			if (target === state) {
				updateSearchActionButton();
				updateSearchReplaceControls();
			}
		}
	}
}

function updateSearchCount() {
	const count = state.searchMatches.length;
	el.searchCount.textContent = `${state.searchIndex + 1} / ${count}`;
	el.searchPrev.disabled = count === 0;
	el.searchNext.disabled = count === 0;
	updateSearchReplaceControls();
}

function changeSearchResultPage(delta) {
	const totalPages = Math.max(1, Math.ceil(state.searchMatches.length / 50));
	const next = Math.max(0, Math.min(totalPages - 1, (state.searchResultPage || 0) + delta));
	if (next === state.searchResultPage) return;
	state.searchResultPage = next;
	renderSearchResults();
	el.searchResults.scrollTop = 0;
}

function renderSearchResults() {
	const count = state.searchMatches.length;
	const totalPages = Math.max(1, Math.ceil(count / 50));
	state.searchResultPage = Math.max(0, Math.min(state.searchResultPage || 0, totalPages - 1));
	const start = state.searchResultPage * 50;
	const end = Math.min(start + 50, count);
	if (el.searchResults.firstElementChild && Number(el.searchResults.firstElementChild.dataset.matchIndex) !== start
		|| el.searchResults.childElementCount > end - start) {
		el.searchResults.replaceChildren();
	}
	for (let i = start + el.searchResults.childElementCount; i < end; i += 1) {
		const match = state.searchMatches[i];
		const button = document.createElement("button");
		button.type = "button";
		button.className = "search-result";
		button.dataset.matchIndex = String(i);
		const page = document.createElement("span");
		page.className = "search-page";
		page.textContent = `第${match.page + 1}页`;
		const text = document.createElement("span");
		const mark = document.createElement("mark");
		mark.textContent = match.text;
		text.append(match.before, mark, match.after);
		button.append(page, text);
		button.addEventListener("click", () => selectSearchMatch(i));
		el.searchResults.append(button);
	}
	for (const button of el.searchResults.children) {
		button.setAttribute("data-current", String(Number(button.dataset.matchIndex) === state.searchIndex));
	}
	el.searchPager.hidden = totalPages <= 1;
	el.searchPageInfo.textContent = `${state.searchResultPage + 1} / ${totalPages}`;
	el.searchPagePrev.disabled = state.searchResultPage <= 0;
	el.searchPageNext.disabled = state.searchResultPage + 1 >= totalPages;
	updateSearchCount();
}

async function selectSearchMatch(index) {
	const tab = documentTab();
	if (!state.searchMatches.length || document.body.hasAttribute("data-busy")) {
		return;
	}
	if (hasPendingCanvasEdit() && !await commitPendingEdit(tab)) return;
	const count = state.searchMatches.length;
	if (!isForegroundDocument(tab) || !count || isDocumentBusy(tab)) {
		return;
	}
	index = (index + count) % count;
	state.searchIndex = index;
	state.searchResultPage = Math.floor(index / 50);
	const match = state.searchMatches[index];
	const target = state;
	const seq = state.searchSeq;
	const sessionSeq = state.sessionSeq;
	const openSeq = state.openSeq;
	clearSearchHighlights();
	renderSearchResults();
	const navigation = target.pageNavigation = { openSeq, index: match.page };
	let landed = false;
	try {
		if (!await pageView.renderPage(match.page, { fit: false, scroll: false, navigation })) {
			return;
		}
		if (target !== state || seq !== state.searchSeq || sessionSeq !== state.sessionSeq || openSeq !== state.openSeq || state.searchIndex !== index || state.pageIndex !== match.page || state.pageNavigation !== navigation) {
			return;
		}
		await nextFrame();
		if (target !== state || seq !== state.searchSeq || sessionSeq !== state.sessionSeq || openSeq !== state.openSeq || state.searchIndex !== index || state.pageIndex !== match.page || state.pageNavigation !== navigation) {
			return;
		}
		for (const shell of el.svgHost.children) renderSearchHighlights(Number(shell.dataset.pageIndex));
		const shell = pageView.pageShell(match.page);
		const mark = shell?.querySelector(".search-highlight.current") || shell?.querySelector(".search-highlight");
		if (mark) {
			const box = mark.getBoundingClientRect();
			const viewer = el.viewerPanel.getBoundingClientRect();
			pageView.scrollViewerBy(box.top + box.height / 2 - viewer.top - el.viewerPanel.clientHeight / 2);
			if (box.left < viewer.left || box.right > viewer.left + el.viewerPanel.clientWidth) {
				el.viewerPanel.scrollLeft += box.left + box.width / 2 - viewer.left - el.viewerPanel.clientWidth / 2;
			}
		} else {
			pageView.scrollToPage(match.page);
		}
		landed = true;
		if (state.editing && shell) {
			const item = canvasEditor.pageItem(match.page, match.id);
			if (item?.type === "TextObject" && !match.parts?.length) {
				state.selectObjects = true;
				pageView.setPan(false);
				canvasEditor.setTool("");
				canvasEditor.select(item);
				updateControls();
			} else canvasEditor.select(null);
		}
		const button = el.searchResults.querySelector("[data-current=true]");
		if (button) {
			const row = button.getBoundingClientRect();
			const panel = el.searchResults.getBoundingClientRect();
			if (row.top < panel.top) {
				el.searchResults.scrollTop += row.top - panel.top;
			} else if (row.bottom > panel.bottom) {
				el.searchResults.scrollTop += row.bottom - panel.bottom;
			}
		}
		return true;
	} finally {
		if (target.pageNavigation === navigation) {
			if (!landed || target !== state || openSeq !== state.openSeq || match.page !== state.pageIndex) target.pageNavigation = null;
			else Object.assign(navigation, { top: state.pageWindow ? pageView.pageWindowTop(state.pageWindow) : el.viewerPanel.scrollTop, left: el.viewerPanel.scrollLeft });
		}
	}
}

function clearSearchHighlights() {
	if (!searchMarkedSurfaces.size) return;
	for (const surface of searchMarkedSurfaces) {
		for (const mark of surface.querySelectorAll(":scope > .search-highlight")) {
			mark.remove();
		}
		delete surface.dataset.hasSearchMark;
	}
	searchMarkedSurfaces.clear();
}

function renderSearchHighlights(index) {
	const shell = pageView.pageShell(index);
	const surface = shell?._surface || shell?.querySelector(":scope > .page-surface");
	if (!surface) {
		return;
	}
	const pageMatches = state.searchMatchMap?.get(index);
	if (surface.dataset.hasSearchMark === "1") {
		for (const mark of surface.querySelectorAll(":scope > .search-highlight")) {
			mark.remove();
		}
		delete surface.dataset.hasSearchMark;
		searchMarkedSurfaces.delete(surface);
	}
	if (!pageMatches?.length) {
		return;
	}
	const current = state.searchMatches[state.searchIndex];
	let added = false;
	for (const match of pageMatches) {
		const isCurrent = match === current;
		for (const box of match.boxes || []) {
			const mark = document.createElement("span");
			mark.className = isCurrent ? "search-highlight current" : "search-highlight";
			mark.style.left = `${box.X * MM_TO_PX}px`;
			mark.style.top = `${box.Y * MM_TO_PX}px`;
			mark.style.width = `${box.W * MM_TO_PX}px`;
			mark.style.height = `${box.H * MM_TO_PX}px`;
			surface.append(mark);
			added = true;
		}
	}
	if (added) {
		surface.dataset.hasSearchMark = "1";
		searchMarkedSurfaces.add(surface);
	}
}

function scheduleOpenActions() {
	if (!state.openActionEnabled || state.openActionFrame) return;
	state.openActionFrame = requestAnimationFrame(() => {
		state.openActionFrame = 0;
		activateOpenActions();
	});
}

async function activateOpenActions(initial = false) {
	if (!state.openActionEnabled || !state.doc || state.editing || state.exporting || !initial && (document.body.hasAttribute("data-busy") || state.openActionTask)) return;
	const pageInfo = state.doc.pages[state.pageIndex];
	const pageID = pageInfo?.id;
	const pending = !initial && state.openActionPending?.sequence === state.openSeq
		&& (state.openActionPending.documentOpened || state.openActionPending.currentPageID === pageID) ? state.openActionPending : null;
	if (!initial) state.openActionPending = null;
	if (!pending && (!pageID || !state.openActionDocument && state.openActionPage === pageID)) return;
	if (!pending && !state.openActionDocument && !pageView.pageHasOpenAction(state.pageIndex)) {
		state.openActionPage = pageID;
		return;
	}
	const task = { sequence: state.openSeq, seen: pending ? pending.seen : new Set(), navigating: false, initial };
	state.openActionTask = task;
	const current = () => task === state.openActionTask && task.sequence === state.openSeq && !state.editing;
	let documentOpened = pending ? pending.documentOpened : state.openActionDocument && state.doc.hasOpenAction !== false;
	let pendingLinks = pending?.links || null;
	let pendingPageID = pending?.sourcePageID || null;
	state.openActionDocument = false;
	state.openActionPage = pageID;
	let deferred = false;
	try {
		while (current()) {
			const index = state.pageIndex;
			const infoAtIndex = state.doc.pages[index];
			const id = pendingPageID || infoAtIndex?.id;
			let links = pendingLinks;
			pendingLinks = null;
			pendingPageID = null;
			if (!links) {
				if (!id || !documentOpened && task.seen.has(id)) break;
				if (!documentOpened) {
					task.seen.add(id);
					state.openActionPage = id;
					if (!pageView.pageHasOpenAction(index)) break;
				}
				const page = await pageView.renderFlowPage(index, { openSeq: task.sequence, priority: 0, throwError: true });
				if (!page || !current()) break;
				links = documentOpened ? await callWASM("ofdgoOpenLinks") : await callWASM("ofdgoOpenLinks", index);
				if (!current()) break;
			}
			for (let i = 0; i < links.length; i++) {
				if (!current()) break;
				const link = links[i];
				const info = state.doc.pages[state.pageIndex];
				const surface = pageView.pageShell(state.pageIndex)?.querySelector(".page-surface");
				const target = pageLinkTarget(link, info, surface, task);
				if (!target) continue;
				if (initial && (target.external || link.attachment || link.sound || link.movie)) {
					state.openActionPending = { sequence: task.sequence, links: links.slice(i), documentOpened, seen: task.seen, sourcePageID: id, currentPageID: info?.id };
					deferred = true;
					return;
				}
				if ((target.external || link.attachment) && !await requestConfirmation(link.attachment
					? `文档请求下载附件，是否继续？\n${link.fileName || ""}` : `文档请求打开链接，是否继续？\n${target.href}`)) return;
				task.navigating = !!link.dest;
				if (await target.activate() === false) return;
				if (task.navigating) await nextFrame();
				task.navigating = false;
			}
			if (documentOpened) documentOpened = false;
			else if (state.doc.pages[state.pageIndex]?.id === id) break;
		}
	} catch (err) {
		if (current()) setStatus(err.message || "动作无法执行");
	} finally {
		if (task === state.openActionTask) {
			if (!deferred) state.openActionPage = state.doc?.pages[state.pageIndex]?.id;
			state.openActionTask = null;
		}
	}
}

async function activateOutline(path) {
	if (document.body.hasAttribute("data-busy") || state.editing) return;
	state.openActionTask = null;
	state.openActionPending = null;
	const sequence = state.openSeq;
	const request = ++state.outlineSeq;
	try {
		const links = await callWASM("ofdgoOutlineLinks", path);
		for (const link of links) {
			if (sequence !== state.openSeq || request !== state.outlineSeq || state.editing) break;
			const page = state.doc?.pages[state.pageIndex];
			const surface = pageView.pageShell(state.pageIndex)?.querySelector(".page-surface");
			const target = pageLinkTarget(link, page, surface);
			if (target && await target.activate() === false) break;
		}
	} catch (err) {
		if (sequence === state.openSeq && request === state.outlineSeq && !state.editing) setStatus(err.message || "目录无法打开");
	}
}

function createOutlineList(outlines, path = [], collapseDeep = false) {
	const items = [];
	const walk = (nodes, prefix, depth) => {
		const siblingCount = nodes.length;
		for (let index = 0; index < siblingCount; index++) {
			const outline = nodes[index];
			const current = prefix.length ? [...prefix, index] : [index];
			const key = outlinePathKey(current);
			const hasChildren = Boolean(outline.children?.length);
			const expanded = hasChildren ? (state.outlineExpanded.get(key) ?? (collapseDeep ? false : Boolean(outline.expanded))) : false;
			items.push({ outline, path: current, key, depth, index, siblingCount, hasChildren, expanded });
			if (expanded) walk(outline.children, current, depth + 1);
		}
	};
	walk(outlines || [], path, path.length);
	const top = state.outlineView?.top ?? state.navigationScroll.get(el.outlinesTab) ?? 0;
	const view = { items, collapseDeep, editing: state.editing, top };
	state.outlineView = view;
	outlineList.set(view);
	return outlineVirtualHost;
}

function createOutlineRow(entry) {
	const { outline, path, depth, hasChildren, expanded } = entry;
	const row = document.createElement("div");
	row.className = "outline-row";
	row.style.setProperty("--outline-depth", String(depth));
	if (hasChildren) {
		const toggle = document.createElement("button");
		toggle.type = "button";
		toggle.className = "outline-toggle";
		toggle.dataset.expanded = String(expanded);
		row.append(toggle);
	} else {
		const spacer = document.createElement("span");
		spacer.className = "outline-toggle-spacer";
		row.append(spacer);
	}
	const interactive = Boolean(outline.actionCount || outline.page || state.editing);
	const link = document.createElement(interactive ? "button" : "span");
	link.className = "outline-link";
	if (interactive) link.type = "button";
	link.classList.toggle("selected", state.editing && sameOutlinePath(path, state.outlineSelection));
	const title = document.createElement("span");
	title.textContent = outline.title;
	link.append(title);
	if (outline.page) {
		const page = document.createElement("span");
		page.className = "outline-page";
		page.textContent = String(outline.page);
		link.append(page);
	}
	row.append(link);
	return row;
}

function revealOutlineSelection(focus = false) {
	const view = outlineList.view;
	if (!view || !state.outlineSelection?.length) return;
	const idx = view.items.findIndex(entry => sameOutlinePath(entry.path, state.outlineSelection));
	if (idx < 0) return;
	const top = outlineList.offsets[idx] ?? 0;
	const bottom = outlineList.offsets[idx + 1] ?? (top + outlineList.rowHeight);
	const scrollTop = outlineVirtualHost.scrollTop;
	const height = outlineVirtualHost.clientHeight;
	if (top < scrollTop) outlineVirtualHost.scrollTop = top;
	else if (height > 0 && bottom > scrollTop + height) outlineVirtualHost.scrollTop = bottom - height;
	outlineList.update(idx);
	if (focus) outlineList.rows.get(idx)?.querySelector(".outline-link")?.focus({ preventScroll: true });
}

async function handleOutlineClick(event) {
	const row = event.target.closest("[data-list-index]");
	const view = outlineList.view;
	if (!row || !view) return;
	const entry = view.items[Number(row.dataset.listIndex)];
	if (!entry) return;
	const toggle = event.target.closest(".outline-toggle");
	if (toggle) {
		event.preventDefault();
		const next = !entry.expanded;
		state.outlineExpanded.set(entry.key, next);
		const currentTop = outlineVirtualHost.scrollTop;
		state.navigationScroll.set(el.outlinesTab, currentTop);
		if (state.outlineView) state.outlineView.top = currentTop;
		createOutlineList(state.doc?.outlines || [], [], view.collapseDeep);
		outlineList.measure();
		return;
	}
	const link = event.target.closest("button.outline-link");
	if (!link) return;
	event.preventDefault();
	const tab = documentTab();
	if (hasPendingCanvasEdit() && !await commitPendingEdit(tab)) return;
	if (!isForegroundDocument(tab) || document.body.hasAttribute("data-busy")) return;
	if (state.editing) {
		state.outlineSelection = entry.path;
		for (const node of outlineVirtualHost.querySelectorAll(".outline-link")) node.classList.toggle("selected", node === link);
		for (const button of el.outlineList.querySelectorAll("[data-outline-action]")) button.disabled = false;
		if (entry.outline.page) pageView.renderPage(entry.outline.page - 1);
		return;
	}
	activateOutline(entry.path);
}

async function handleOutlineKeyDown(event) {
	if (!state.editing || event.defaultPrevented || event.isComposing || !event.altKey || event.ctrlKey || event.metaKey || event.shiftKey
		|| !["ArrowUp", "ArrowDown"].includes(event.key)) return;
	const link = event.target.closest("button.outline-link");
	const row = link?.closest("[data-list-index]");
	const view = outlineList.view;
	if (!row || !view) return;
	const entry = view.items[Number(row.dataset.listIndex)];
	if (!entry) return;
	event.preventDefault();
	const target = entry.index + (event.key === "ArrowUp" ? -1 : 1);
	if (event.repeat || document.body.hasAttribute("data-busy") || target < 0 || target >= entry.siblingCount) return;
	const owner = documentTab();
	if (hasPendingCanvasEdit() && !await commitPendingEdit(owner, { requireEditing: true })) return;
	if (!isForegroundDocument(owner) || !owner.state.editing || document.body.hasAttribute("data-busy")) return;
	const current = entry.path, path = current.slice(0, -1);
	if (await changeDocument("ofdgoMoveOutline", null, current, path, target) && isForegroundDocument(owner)) {
		revealOutlineSelection(true);
	}
}

function createSparsePages(count, baseWidth, baseHeight, pageIds, pageIdRange, overrides, idToIndex) {
	const rangeStart = typeof pageIdRange?.start === "number" && Number.isFinite(pageIdRange.start) ? pageIdRange.start : null;
	const rangeStep = typeof pageIdRange?.step === "number" && Number.isFinite(pageIdRange.step) ? pageIdRange.step : null;
	const defaultPageID = (index) => {
		if (pageIds && index < pageIds.length) return pageIds[index];
		if (rangeStart !== null && rangeStep !== null) return String(rangeStart + index * rangeStep);
		return String(index + 1);
	};
	const makePage = (index) => {
		const ov = overrides.get(index);
		return {
			index,
			id: ov?.id !== undefined ? ov.id : defaultPageID(index),
			width: ov?.width ?? baseWidth,
			height: ov?.height ?? baseHeight,
			hasOpenAction: ov?.hasOpenAction ?? false,
		};
	};
	const cache = new Map();
	const getPage = (index) => {
		let page = cache.get(index);
		if (!page) {
			page = makePage(index);
			if (cache.size >= 2048) cache.delete(cache.keys().next().value);
			cache.set(index, page);
		}
		return page;
	};
	const pages = new Proxy([], {
		get(target, prop, receiver) {
			if (prop === "length") return count;
			if (prop === Symbol.iterator) {
				return function* () {
					for (let i = 0; i < count; i++) yield getPage(i);
				};
			}
			if (prop === "entries") {
				return function* () {
					for (let i = 0; i < count; i++) yield [i, getPage(i)];
				};
			}
			if (prop === "map") {
				return (fn, thisArg) => {
					const out = new Array(count);
					for (let i = 0; i < count; i++) out[i] = fn.call(thisArg, getPage(i), i, pages);
					return out;
				};
			}
			if (prop === "forEach") {
				return (fn, thisArg) => {
					for (let i = 0; i < count; i++) fn.call(thisArg, getPage(i), i, pages);
				};
			}
			if (prop === "slice") {
				return (start = 0, end = count) => {
					const from = start < 0 ? Math.max(0, count + start) : Math.min(count, start);
					const to = end < 0 ? Math.max(0, count + end) : Math.min(count, end);
					const out = new Array(Math.max(0, to - from));
					for (let i = from; i < to; i++) out[i - from] = getPage(i);
					return out;
				};
			}
			if (prop === "findIndex") {
				return (fn, thisArg) => {
					for (let i = 0; i < count; i++) if (fn.call(thisArg, getPage(i), i, pages)) return i;
					return -1;
				};
			}
			if (typeof prop === "string") {
				const idx = Number(prop);
				if (Number.isInteger(idx) && idx >= 0 && idx < count && String(idx) === prop) return getPage(idx);
			}
			return Reflect.get(target, prop, receiver);
		},
		has(target, prop) {
			if (typeof prop === "string") {
				const idx = Number(prop);
				if (Number.isInteger(idx) && idx >= 0 && idx < count && String(idx) === prop) return true;
			}
			return Reflect.has(target, prop);
		},
		set(target, prop, value, receiver) {
			if (typeof prop === "string") {
				const idx = Number(prop);
				if (Number.isInteger(idx) && idx >= 0 && idx < count && String(idx) === prop) {
					const previous = overrides.get(idx);
					const oldID = previous?.id ?? defaultPageID(idx);
					const oldKey = referenceIDKey(oldID);
					if (idToIndex.get(oldKey) === idx) idToIndex.delete(oldKey);
					overrides.set(idx, value);
					cache.set(idx, value);
					if (value?.id !== undefined) idToIndex.set(referenceIDKey(value.id), idx);
					return true;
				}
			}
			return Reflect.set(target, prop, value, receiver);
		},
		ownKeys(target) {
			const keys = new Array(count + 1);
			for (let i = 0; i < count; i++) keys[i] = String(i);
			keys[count] = "length";
			for (const key of Reflect.ownKeys(target)) {
				if (key === "length") continue;
				if (typeof key === "string") {
					const idx = Number(key);
					if (Number.isInteger(idx) && idx >= 0 && idx < count && String(idx) === key) continue;
				}
				keys.push(key);
			}
			return keys;
		},
		getOwnPropertyDescriptor(target, prop) {
			if (prop === "length") return { value: count, writable: true, enumerable: false, configurable: false };
			if (typeof prop === "string") {
				const idx = Number(prop);
				if (Number.isInteger(idx) && idx >= 0 && idx < count && String(idx) === prop) {
					return { value: getPage(idx), writable: true, enumerable: true, configurable: true };
				}
			}
			return Reflect.getOwnPropertyDescriptor(target, prop);
		},
	});
	sparsePagesMeta.set(pages, { count, baseWidth, baseHeight, overrides, idToIndex, pageIds, pageIdRange: rangeStart !== null && rangeStep !== null ? { start: rangeStart, step: rangeStep } : null, defaultPageID, idIndexBuilt: false, cache, makePage, pendingInfo: new Map() });
	return pages;
}

function normalizeDocument(doc) {
	if (!doc || typeof doc !== "object") return doc;
	const count = doc.pageCount || 0;
	if (!doc.defaultPageSize || count <= 0 || doc.pages?.length >= count) return doc;
	const baseWidth = doc.defaultPageSize.width || 210;
	const baseHeight = doc.defaultPageSize.height || 297;
	const pageIds = Array.isArray(doc.pageIds) && doc.pageIds.length > 0 ? doc.pageIds : null;
	const pageIdRange = doc.pageIdRange && typeof doc.pageIdRange.start === "number" && typeof doc.pageIdRange.step === "number" ? doc.pageIdRange : null;
	const overrides = new Map();
	const idToIndex = new Map();
	const rawOverrides = doc.pageOverrides;
	if (Array.isArray(rawOverrides)) {
		for (const item of rawOverrides) {
			if (typeof item?.index === "number" && item.index >= 0 && item.index < count) {
				overrides.set(item.index, item);
				if (item.id !== undefined) idToIndex.set(referenceIDKey(item.id), item.index);
			}
		}
	} else if (rawOverrides && typeof rawOverrides === "object") {
		for (const [key, item] of Object.entries(rawOverrides)) {
			const idx = Number(key);
			if (Number.isInteger(idx) && idx >= 0 && idx < count && item && typeof item === "object") {
				overrides.set(idx, item);
				if (item.id !== undefined) idToIndex.set(referenceIDKey(item.id), idx);
			}
		}
	}
	if (count <= 4096) {
		const pages = new Array(count);
		for (let i = 0; i < count; i++) {
			const ov = overrides.get(i);
			pages[i] = {
				index: i,
				id: ov?.id !== undefined ? ov.id : pageIds && i < pageIds.length ? pageIds[i] : pageIdRange ? String(pageIdRange.start + i * pageIdRange.step) : String(i + 1),
				width: ov?.width ?? baseWidth,
				height: ov?.height ?? baseHeight,
				hasOpenAction: ov?.hasOpenAction ?? false,
			};
		}
		doc.pages = pages;
		return doc;
	}
	doc.pages = createSparsePages(count, baseWidth, baseHeight, pageIds, pageIdRange, overrides, idToIndex);
	return doc;
}

function syncPageID(index, id, targetState = state) {
	const doc = targetState?.doc;
	if (!doc || index < 0 || index >= (doc.pageCount || 0) || id === undefined || id === null || id === "") return;
	const sparse = sparsePagesMeta.get(doc.pages);
	if (!sparse) return;
	const ov = sparse.overrides.get(index);
	const currentID = ov?.id ?? sparse.defaultPageID(index);
	if (currentID === id) return;
	const oldKey = referenceIDKey(currentID);
	if (sparse.idToIndex.get(oldKey) === index) sparse.idToIndex.delete(oldKey);
	const next = ov ? { ...ov, id } : { ...sparse.makePage(index), id };
	sparse.overrides.set(index, next);
	const cached = sparse.cache.get(index);
	if (cached) cached.id = id;
	sparse.idToIndex.set(referenceIDKey(id), index);
}

async function ensurePageInfos(indices, tab = documentTab()) {
	const targetState = tab?.state;
	const doc = targetState?.doc;
	if (!doc || !targetState.ready || targetState.wasmExited) return;
	const sparse = sparsePagesMeta.get(doc.pages);
	if (!sparse) return;
	const missing = [];
	const seen = new Set();
	for (const raw of indices || []) {
		const idx = Number(raw);
		if (!Number.isInteger(idx) || idx < 0 || idx >= sparse.count || seen.has(idx)) continue;
		seen.add(idx);
		if (sparse.overrides.has(idx) || sparse.pendingInfo.has(idx)) continue;
		if (sparse.pageIds && idx < sparse.pageIds.length && sparse.pageIds[idx]) continue;
		missing.push(idx);
	}
	if (!missing.length) return;
	missing.sort((a, b) => a - b);
	const openSeq = targetState.openSeq;
	for (let offset = 0; offset < missing.length; offset += 128) {
		const batch = missing.slice(offset, offset + 128);
		const promise = callTabWASM(tab, "ofdgoPageInfos", batch, wasmCallOptions({ priority: 4, background: true }))
			.then(list => {
				if (tab.closed || targetState.openSeq !== openSeq || targetState.doc !== doc) return;
				for (const item of list || []) {
					if (typeof item?.index !== "number" || item.index < 0 || item.index >= sparse.count) continue;
					const previous = sparse.overrides.get(item.index);
					const oldID = previous?.id ?? sparse.defaultPageID(item.index);
					const oldKey = referenceIDKey(oldID);
					if (sparse.idToIndex.get(oldKey) === item.index) sparse.idToIndex.delete(oldKey);
					sparse.overrides.set(item.index, item);
					sparse.cache.set(item.index, item);
					if (item.id !== undefined) sparse.idToIndex.set(referenceIDKey(item.id), item.index);
				}
			})
			.catch(() => {})
			.finally(() => {
				for (const idx of batch) {
					if (sparse.pendingInfo.get(idx) === promise) sparse.pendingInfo.delete(idx);
				}
			});
		for (const idx of batch) sparse.pendingInfo.set(idx, promise);
		await promise;
	}
}

function pageIDAt(doc, index) {
	if (!doc || index < 0 || index >= (doc.pageCount || 0)) return "";
	const sparse = sparsePagesMeta.get(doc.pages);
	if (sparse) {
		const ov = sparse.overrides.get(index);
		if (ov?.id !== undefined) return ov.id;
		return sparse.defaultPageID(index);
	}
	return doc.pages?.[index]?.id ?? String(index + 1);
}

function allPageIDSet(doc = state.doc) {
	const ids = new Set();
	if (!doc) return ids;
	const count = doc.pageCount || 0;
	const sparse = sparsePagesMeta.get(doc.pages);
	if (sparse) {
		for (let i = 0; i < count; i++) {
			const id = sparse.overrides.get(i)?.id ?? sparse.defaultPageID(i);
			ids.add(id);
		}
		return ids;
	}
	for (let i = 0; i < count; i++) {
		const page = doc.pages[i];
		if (page) ids.add(page.id);
	}
	return ids;
}

function pageSelectIndices(count, ...anchors) {
	if (count <= PAGE_SELECT_LIMIT) {
		const all = new Array(count);
		for (let i = 0; i < count; i++) all[i] = i;
		return all;
	}
	const set = new Set();
	const addRange = (start, end) => {
		const from = Math.max(0, start), to = Math.min(count - 1, end);
		for (let i = from; i <= to; i++) set.add(i);
	};
	addRange(0, 99);
	addRange(count - 100, count - 1);
	for (const anchor of anchors) {
		const index = Number(anchor);
		if (Number.isInteger(index) && index >= 0 && index < count) addRange(index - 150, index + 150);
	}
	return [...set].sort((a, b) => a - b);
}

function pageSelectChoices(count, valueOf, ...anchors) {
	const indices = pageSelectIndices(count, ...anchors);
	const choices = new Array(indices.length);
	for (let i = 0; i < indices.length; i++) {
		const index = indices[i];
		choices[i] = [valueOf(index), `第${index + 1}页`];
	}
	return choices;
}

function populatePageSelect(select, count, selectedIndex, valueOf) {
	const fragment = document.createDocumentFragment();
	for (const index of pageSelectIndices(count, selectedIndex, state.pageIndex)) {
		fragment.append(new Option(`第${index + 1}页`, valueOf(index)));
	}
	select.replaceChildren(fragment);
}

function ensurePageSelectOption(select, pageIndex) {
	const index = Number(pageIndex);
	const count = state.doc?.pageCount || 0;
	if (!Number.isInteger(index) || index < 0 || index >= count) return false;
	const value = String(index);
	for (const option of select.options) {
		if (option.value === value) return true;
	}
	const option = new Option(`第${index + 1}页`, value);
	let before = null;
	for (const existing of select.options) {
		if (Number(existing.value) > index) {
			before = existing;
			break;
		}
	}
	select.insertBefore(option, before);
	return true;
}

function setPageOpenAction(index, hasOpenAction, trigger = false) {
	const doc = state.doc;
	if (!doc || index < 0 || index >= (doc.pageCount || 0)) return;
	let previous = false;
	const sparse = sparsePagesMeta.get(doc.pages);
	if (sparse) {
		const ov = sparse.overrides.get(index);
		previous = Boolean(ov?.hasOpenAction);
		if (ov) ov.hasOpenAction = hasOpenAction;
		else sparse.overrides.set(index, { ...sparse.makePage(index), hasOpenAction });
		const cached = sparse.cache.get(index);
		if (cached) cached.hasOpenAction = hasOpenAction;
	} else {
		const page = doc.pages?.[index];
		if (!page) return;
		previous = Boolean(page.hasOpenAction);
		page.hasOpenAction = hasOpenAction;
	}
	if (trigger && hasOpenAction && index === state.pageIndex && !state.editing && state.openActionEnabled) {
		const pageID = pageIDAt(doc, index);
		if (!previous && state.openActionPage === pageID) state.openActionPage = null;
		scheduleOpenActions();
	}
}

function pageIndexByID(pages, id) {
	if (!pages) return -1;
	const sparse = sparsePagesMeta.get(pages);
	if (sparse) {
		const key = referenceIDKey(id);
		if (sparse.pageIds) {
			if (!sparse.idIndexBuilt) {
				for (let i = 0; i < sparse.count; i++) {
					const raw = sparse.overrides.get(i)?.id ?? (i < sparse.pageIds.length ? sparse.pageIds[i] : String(i + 1));
					if (raw !== undefined) sparse.idToIndex.set(referenceIDKey(raw), i);
				}
				sparse.idIndexBuilt = true;
			}
			return sparse.idToIndex.has(key) ? sparse.idToIndex.get(key) : -1;
		}
		if (sparse.idToIndex.has(key)) return sparse.idToIndex.get(key);
		if (/^(?:0|[1-9]\d*)$/.test(key)) {
			const num = Number(key);
			if (Number.isSafeInteger(num)) {
				let candidate = -1;
				if (sparse.pageIdRange) {
					const { start, step } = sparse.pageIdRange;
					if (step !== 0) {
						const diff = num - start;
						if (diff % step === 0) candidate = diff / step;
					}
				} else if (num >= 1 && num <= sparse.count) {
					candidate = num - 1;
				}
				if (candidate >= 0 && candidate < sparse.count) {
					const ov = sparse.overrides.get(candidate);
					if (!ov || ov.id === undefined || referenceIDKey(ov.id) === key) return candidate;
				}
			}
		}
		return -1;
	}
	let indexes = pageIndexes.get(pages);
	if (!indexes) {
		indexes = new Map(pages.map((page, position) => [referenceIDKey(page.id), {page, position}]));
		pageIndexes.set(pages, indexes);
	}
	const entry = indexes.get(referenceIDKey(id));
	return entry ? entry.page.index ?? entry.position : -1;
}

function referenceIDKey(id) {
	const value = String(id ?? ""), trimmed = value.replace(/^[ \t\r\n]+|[ \t\r\n]+$/g, "");
	return /^\d+$/.test(trimmed) && Number(trimmed) > 0 && Number(trimmed) <= 4294967295 ? trimmed.replace(/^0+(?=\d)/, "") : value;
}

function selectedPageIndexes() {
	if (!state.pageSelection.size) return state.pageMultiSelect ? [] : [state.pageIndex];
	return [...state.pageSelection].map(id => pageIndexByID(state.doc.pages, id)).filter(index => index >= 0).sort((a, b) => a - b);
}

function changeSelectedPages(action, direction = 0) {
	const indexes = selectedPageIndexes();
	if (!indexes.length) return;
	if (indexes.length === 1) return changeDocument("ofdgoChangePage", null, action, indexes[0], ...(direction ? [indexes[0] + direction] : []));
	const at = direction < 0 ? indexes[0] - 1 : indexes.at(-1) + 2;
	return changeDocument("ofdgoBatchPages", null, action, selectedPageRange(), ...(direction ? [at] : []));
}

function selectedPageRange(indexes = selectedPageIndexes()) {
	const pages = indexes.map(index => index + 1);
	const ranges = [];
	for (let i = 0; i < pages.length; i++) {
		const first = pages[i];
		while (pages[i + 1] === pages[i] + 1) i++;
		ranges.push(first === pages[i] ? String(first) : `${first}-${pages[i]}`);
	}
	return ranges.join(",");
}

function syncPageSelection() {
	if (!state.editing) state.pageMultiSelect = false;
	el.pageList.toggleAttribute("data-page-selection", Boolean(state.editing && (state.pageSelection.size || state.pageMultiSelect)));
	el.pageSelectionTools.hidden = !state.editing || !state.pageMultiSelect || el.pageList.hidden;
	el.pageSelectionCount.textContent = `已选${state.pageSelection.size}页`;
	const allSelected = state.pageSelection.size === state.doc?.pageCount;
	el.selectAllPages.textContent = allSelected ? "取消" : "全选";
	for (const button of el.pageList.children) {
		if (!button.classList.contains("page-list-item")) continue;
		if (state.editing) button.setAttribute("data-pressed", String(state.pageSelection.has(pageIDAt(state.doc, Number(button.dataset.pageIndex)))));
		else button.removeAttribute("data-pressed");
	}
}

async function selectThumbnailPage(event, index) {
	if (document.body.hasAttribute("data-busy")) return;
	if (event.pointerId === state.pageTouchPointer) {
		state.pageTouchPointer = null;
		return;
	}
	const tab = documentTab();
	if (hasPendingCanvasEdit() && !await commitPendingEdit(tab)) return;
	if (!isForegroundDocument(tab) || !state.doc || index < 0 || index >= state.doc.pageCount || document.body.hasAttribute("data-busy")) return;
	if (state.editing) {
		const sparse = sparsePagesMeta.get(state.doc.pages);
		if (sparse && !sparse.overrides.has(index) && sparse.pageIds && (index >= sparse.pageIds.length || !sparse.pageIds[index])) {
			await ensurePageInfos([index], tab);
			if (!isForegroundDocument(tab) || !state.doc || !state.editing || document.body.hasAttribute("data-busy")) return;
		}
		const page = state.doc.pages[index], additive = event.ctrlKey || event.metaKey || state.pageMultiSelect;
		if (!additive) state.pageSelection.clear();
		if (event.shiftKey) {
			let anchor = pageIndexByID(state.doc.pages, state.pageSelectionAnchor);
			if (anchor < 0) anchor = state.pageIndex;
			for (let i = Math.min(anchor, index); i <= Math.max(anchor, index); i++) state.pageSelection.add(state.doc.pages[i].id);
		} else {
			if (additive && state.pageSelection.has(page.id)) state.pageSelection.delete(page.id);
			else state.pageSelection.add(page.id);
			state.pageSelectionAnchor = page.id;
		}
		syncPageSelection();
		updateControls();
		if (additive || event.shiftKey) return;
	}
	return pageView.renderPage(index);
}

el.selectAllPages.addEventListener("click", async () => {
	const tab = documentTab();
	if (document.body.hasAttribute("data-busy")) return;
	if (hasPendingCanvasEdit() && !await commitPendingEdit(tab)) return;
	if (!isForegroundDocument(tab) || !state.doc || document.body.hasAttribute("data-busy")) return;
	state.pageSelection = state.pageSelection.size === state.doc.pageCount ? new Set() : allPageIDSet(state.doc);
	syncPageSelection();
	updateControls();
});

el.finishPageSelection.addEventListener("click", async () => {
	const tab = documentTab();
	if (hasPendingCanvasEdit() && !await commitPendingEdit(tab)) return;
	if (!isForegroundDocument(tab)) return;
	state.pageMultiSelect = false;
	syncPageSelection();
	updateControls();
});

el.pageList.addEventListener("pointerdown", event => {
	cancelPageTouch?.();
	state.pageTouchPointer = null;
	if (!state.editing || event.pointerType !== "touch" || !event.isPrimary || document.body.hasAttribute("data-busy")) return;
	const button = event.target.closest(".page-list-item");
	if (!button || event.target.closest(".thumb-grip")) return;
	const seq = state.openSeq, pointer = event.pointerId;
	const timer = setTimeout(() => {
		if (seq !== state.openSeq || !state.editing || document.body.hasAttribute("data-busy")) return;
		if (!state.pageMultiSelect) state.pageSelection.clear();
		state.pageMultiSelect = true;
		state.pageTouchPointer = pointer;
		state.pageSelection.add(state.doc.pages[Number(button.dataset.pageIndex)].id);
		syncPageSelection();
		updateControls();
	}, 450);
	const finish = next => {
		if (next.pointerId !== pointer) return;
		cancelPageTouch?.();
	};
	cancelPageTouch = () => {
		clearTimeout(timer);
		el.pageList.removeEventListener("pointermove", move);
		el.pageList.removeEventListener("pointerup", finish);
		el.pageList.removeEventListener("pointercancel", finish);
		el.pageList.removeEventListener("lostpointercapture", finish);
		cancelPageTouch = null;
	};
	const move = next => {
		if (Math.hypot(next.clientX - event.clientX, next.clientY - event.clientY) > 8) finish(next);
	};
	el.pageList.addEventListener("pointermove", move);
	el.pageList.addEventListener("pointerup", finish);
	el.pageList.addEventListener("pointercancel", finish);
	el.pageList.addEventListener("lostpointercapture", finish);
});

function syncThumbnailTabIndex(preferredIndex = null) {
	const items = [...el.pageList.children].filter(node => node.classList.contains("page-list-item"));
	if (!items.length) return;
	let active = preferredIndex !== null ? items.find(node => Number(node.dataset.pageIndex) === preferredIndex) : null;
	if (!active) {
		const focused = document.activeElement?.closest?.(".page-list-item");
		if (focused && el.pageList.contains(focused)) active = focused;
	}
	if (!active) active = items.find(node => Number(node.dataset.pageIndex) === state.pageIndex) || items[0];
	for (const item of items) {
		const nextTabIndex = item === active ? 0 : -1;
		if (item.tabIndex !== nextTabIndex) item.tabIndex = nextTabIndex;
	}
}

el.pageList.addEventListener("focusin", event => {
	const button = event.target?.closest?.(".page-list-item");
	if (button && el.pageList.contains(button)) syncThumbnailTabIndex(Number(button.dataset.pageIndex));
});

el.pageList.addEventListener("keydown", event => {
	const button = event.target?.closest(".page-list-item");
	if (state.thumbnailWindow && button && !event.altKey && !event.ctrlKey && !event.metaKey && !event.isComposing) {
		const index = Number(button.dataset.pageIndex);
		const columns = state.pageLayout > 1 ? 2 : 1;
		const next = { ArrowUp: index - columns, ArrowDown: index + columns, ArrowLeft: index - 1, ArrowRight: index + 1, Home: 0, End: state.doc.pageCount - 1 }[event.key];
		if (next >= 0 && next < state.doc.pageCount) {
			event.preventDefault();
			pageView.revealThumbnail(next);
			syncThumbnailTabIndex(next);
			state.thumbnailWindow.nodes.get(next)?.focus({ preventScroll: true });
			return;
		}
	}
	if (!state.editing || event.isComposing || document.body.hasAttribute("data-busy")) return;
	if ((event.ctrlKey || event.metaKey) && !event.altKey && event.key.toLowerCase() === "a") {
		state.pageSelection = allPageIDSet(state.doc);
	} else if (event.key === "Escape") {
		state.pageSelection.clear();
		state.pageSelectionAnchor = null;
		state.pageMultiSelect = false;
	} else return;
	event.preventDefault();
	event.stopPropagation();
	syncPageSelection();
	updateControls();
});

function pageDropIndex(indexes, target, after) {
	const position = target + Number(after);
	return position - indexes.filter(index => index < position).length;
}

function selectDragPages(index) {
	if (!state.pageSelection.has(state.doc.pages[index].id)) {
		state.pageSelection = new Set([state.doc.pages[index].id]);
		state.pageSelectionAnchor = state.doc.pages[index].id;
		syncPageSelection();
		updateControls();
	}
	return selectedPageIndexes();
}

function enablePageDrag(button, index) {
	const grip = document.createElement("span");
	grip.className = "thumb-grip";
	grip.title = "拖动排序";
	button.append(grip);
	grip.addEventListener("click", event => event.stopPropagation());
	grip.addEventListener("pointerdown", event => {
		if (event.button !== 0 || document.body.hasAttribute("data-busy")) return;
		event.preventDefault();
		event.stopPropagation();
		const owner = documentTab(), content = documentContentKey(state), seq = state.openSeq, pointer = event.pointerId;
		const active = () => isForegroundDocument(owner) && content === documentContentKey(state) && owner.state.editing && !document.body.hasAttribute("data-busy");
		const indexes = selectDragPages(index);
		state.pageDragIndex = index;
		let x = event.clientX, y = event.clientY, position = null, marker = null, frame = 0, dragging = false, dirty = false;
		const clearMarker = () => { marker?.classList.remove("drop-before", "drop-after"); marker = null; };
		const locate = () => {
			clearMarker();
			position = null;
			const node = document.elementFromPoint(x, y)?.closest(".page-list-item");
			if (!node || !el.pageList.contains(node)) return;
			const rect = node.getBoundingClientRect(), after = state.pageLayout > 1 ? x > rect.left + rect.width / 2 : y > rect.top + rect.height / 2;
			const target = Number(node.dataset.pageIndex), to = pageDropIndex(indexes, target, after);
			if (indexes.some((index, offset) => index !== to + offset)) {
				position = target + Number(after);
				marker = node;
				marker.classList.add(after ? "drop-after" : "drop-before");
			}
		};
		const scheduleTick = () => {
			if (!frame) frame = requestAnimationFrame(tick);
		};
		const tick = () => {
			frame = 0;
			if (!isForegroundDocument(owner) || seq !== owner.state.openSeq || !owner.state.editing) { finish(false); return; }
			if (!dragging) return;
			const rect = el.navigationContent.getBoundingClientRect();
			const delta = y < rect.top + 48 ? -10 : y > rect.bottom - 48 ? 10 : 0;
			if (delta) {
				if (state.thumbnailWindow) pageView.scrollPageWindowBy(state.thumbnailWindow, delta);
				else el.navigationContent.scrollTop += delta;
				pageView.syncThumbnailWindow();
				dirty = false;
				locate();
				scheduleTick();
			} else if (dirty) {
				dirty = false;
				locate();
			}
		};
		const move = next => {
			if (next.pointerId !== pointer) return;
			x = next.clientX; y = next.clientY;
			dragging ||= Math.hypot(x - event.clientX, y - event.clientY) > 4;
			button.classList.toggle("reordering", dragging);
			if (dragging) {
				dirty = true;
				scheduleTick();
			}
		};
		const finish = async commit => {
			owner.state.pageDragIndex = null;
			if (frame) { cancelAnimationFrame(frame); frame = 0; }
			grip.removeEventListener("pointermove", move);
			grip.removeEventListener("pointerup", up);
			grip.removeEventListener("pointercancel", cancel);
			grip.removeEventListener("lostpointercapture", cancel);
			clearMarker();
			button.classList.remove("reordering");
			if (grip.hasPointerCapture(pointer)) grip.releasePointerCapture(pointer);
			if (commit && dragging && position !== null && seq === state.openSeq && active()) {
				await waitLightEdit(owner);
				if (!active()) return;
				if (!await canvasEditor.flushInk() || !active()) return;
				if ((canvasEditor.nudge || canvasEditor.nudgeCommit) && (!await canvasEditor.commitNudge() || !active())) return;
				if (!await canvasEditor.commitText() || !active() || !await canvasEditor.commitCrop() || !active()) return;
				await waitLightEdit(owner);
				if (!active()) return;
				const latestIndexes = selectedPageIndexes();
				const moveIndexes = latestIndexes.length ? latestIndexes : indexes.filter(pageIdx => pageIdx >= 0 && pageIdx < state.doc.pageCount);
				const movePosition = Math.max(0, Math.min(position, state.doc.pageCount));
				if (moveIndexes.length) await changeDocument("ofdgoBatchPages", null, "move", selectedPageRange(moveIndexes), movePosition);
			}
		};
		const up = next => { if (next.pointerId === pointer) finish(true); };
		const cancel = () => finish(false);
		grip.setPointerCapture(pointer);
		grip.addEventListener("pointermove", move);
		grip.addEventListener("pointerup", up);
		grip.addEventListener("pointercancel", cancel);
		grip.addEventListener("lostpointercapture", cancel);
	});
	button.addEventListener("keydown", async event => {
		if (!event.altKey || !["ArrowUp", "ArrowDown"].includes(event.key) || document.body.hasAttribute("data-busy")) return;
		event.preventDefault();
		const owner = documentTab(), content = documentContentKey(state);
		const active = () => isForegroundDocument(owner) && content === documentContentKey(state) && owner.state.editing && !document.body.hasAttribute("data-busy");
		const indexes = selectDragPages(index), direction = event.key === "ArrowUp" ? -1 : 1;
		const target = direction < 0 ? indexes[0] - 1 : indexes.at(-1) + 1;
		if (target >= 0 && target < state.doc.pageCount) {
			await waitLightEdit(owner);
			if (!active()) return;
			if (!await canvasEditor.flushInk() || !active()) return;
			if ((canvasEditor.nudge || canvasEditor.nudgeCommit) && (!await canvasEditor.commitNudge() || !active())) return;
			if (!await canvasEditor.commitText() || !active() || !await canvasEditor.commitCrop() || !active()) return;
			await waitLightEdit(owner);
			if (!active()) return;
			const latestIndexes = selectDragPages(index);
			const latestTarget = direction < 0 ? latestIndexes[0] - 1 : latestIndexes.at(-1) + 1;
			if (latestTarget < 0 || latestTarget >= state.doc.pageCount) return;
			const focus = (direction < 0 ? latestTarget : latestTarget - latestIndexes.length + 1) + latestIndexes.indexOf(index);
			if (await changeSelectedPages("move", direction) && isForegroundDocument(owner)) {
				pageView.revealThumbnail(focus);
				el.pageList.querySelector(`[data-page-index="${focus}"]`)?.focus({ preventScroll: true });
			}
		}
	});
}

function conversionWarningText(warning) {
	const location = [];
	const doc = warning.document || 0;
	const page = warning.page || 0;
	const offset = warning.offset || 0;
	const part = warning.part || "";
	const element = warning.element || "";
	const rawMessage = warning.message || "";
	if (doc > 1) location.push(`第${doc}文档`);
	if (page > 0) location.push(`第${page}页`);
	if (part) location.push(part);
	if (element) location.push(element);
	if (offset > 0) location.push(`位置${offset}`);
	const messages = [
		[/^PDF output intents preserved as metadata; not applied to rendering$/, "输出配置仅保留元数据"],
		[/^PDF annotation has no usable static appearance$/, "注解缺少可用外观"],
		[/^invalid PDF widget appearance replaced from field properties$/, "控件外观已按属性重建"],
		[/^PDF 3D rendering unavailable; normal appearance retained:/, "三维内容使用静态外观"],
		[/^PDF 3D markup default view visibility applied; view switching not transferred$/, "三维视图仅保留默认状态"],
		[/^package part has no declared ContentType, skipped unless referenced$/, "包内未声明类型的孤立部件已跳过"],
		[/^(?:PNG pHYs chunk|JPEG JFIF header|JPEG EXIF header|TIFF header) has zero (?:physical density|pixel density|resolution), falling back to 96 DPI$/, "图像物理分辨率缺失或为零，已回退为 96 DPI"],
		[/^cross-dialect structure namespace /, "文档结构混用跨方言命名空间，已按兼容模式读取"],
		[/^OpenType cmap subtable .* has non-zero language /, "字体编码表携带非标准语言标记，已忽略"],
		[/^JPEG XR container tag .* exceeds available /, "JPEG XR 码流声明长度越界，已按实际长度截断"],
		[/^JPEG XR frequency mode subsequent header bytes used 0xFF escape/, "JPEG XR 频率模式头使用非标逃逸值，已恢复"]
	];
	const message = messages.find(([pattern]) => pattern.test(rawMessage))?.[1] || rawMessage;
	return `${location.length ? location.join(" · ") + "：" : ""}${message}`;
}

function renderMeta(keepDetails = false) {
	renderSecurity();
	el.conversionNotice.hidden = !state.conversionWarnings.length;
	const tabID = documentTab().id;
	const revision = state.editorInfo?.revision ?? null;
	renderMetaContent(el.conversionWarnings, [tabID, state.openSeq, state.conversionWarnings], () => {
		el.conversionWarnings.replaceChildren(...state.conversionWarnings.map(warning => {
			const item = document.createElement("p");
			item.textContent = conversionWarningText(warning);
			return item;
		}));
	});
	const doc = state.doc || {};
	updateDocumentControls();
	renderMetaContent(el.documentSelect, [tabID, state.openSeq, revision, doc.documentIndex ?? null, doc.documentVersion || "", doc.documents || null], () => {
		el.documentSelect.replaceChildren(...(doc.documents || []).map(entry => {
			const option = document.createElement("option");
			option.value = String(entry.index);
			const title = String(entry.title || "").replace(/\s+/g, " ").trim() || "未命名";
			const label = `${entry.index + 1} · ${title}`;
			option.textContent = label;
			option.title = label;
			return option;
		}));
	});
	el.documentSelect.value = String(doc.documentIndex || 0);
	el.documentSelect.title = el.documentSelect.selectedOptions[0]?.title || "切换文档";
	el.metaPanel.setAttribute("data-busy", String(!!doc.detailsPending));
	document.title = `${nativeHost ? "OFDGo" : "OFDGo WebUI"} - ${state.doc ? state.fileName : "OFD编辑器"}`;
	el.metaFile.textContent = state.doc ? state.fileName : "-";
	el.metaTitle.textContent = doc.title || "-";
	el.metaAuthor.textContent = doc.author || "-";
	for (const [field, value] of [
		[el.metaSubject, (doc.subject || "").trim()],
		[el.metaCreationDate, formatDocumentTime(doc.creationDate)],
		[el.metaModDate, formatDocumentTime(doc.modDate)],
		[el.metaCreator, [doc.creator, doc.creatorVersion].filter(Boolean).join(" ")],
	]) {
		field.textContent = value;
		field.parentElement.hidden = !value;
	}
	el.metaType.textContent = doc.docType || "-";
	el.metaVersion.textContent = doc.version || "-";
	el.metaFonts.textContent = String(doc.fontCount || 0);
	el.pageTotal.textContent = String(doc.pageCount || 0);
	if (keepDetails && doc.detailsPending) return;
	el.metaSignatures.textContent = doc.detailsPending && !doc.signaturesChecked ? "正在检查签名" : doc.detailsError ? "读取失败" : String(doc.signatureCount || 0);
	updateStructureControls();
	renderMetaContent(el.docFontList, [tabID, state.openSeq, revision, doc.documentIndex ?? null, doc.documentVersion || "", doc.fonts || null, state.editing, state.fontProcessResult || null], renderDocumentFonts);
	refreshEditorFonts();
	updateLocalFontButton();
}

function sameMetaKey(prev, next) {
	if (Object.is(prev, next)) return true;
	if (!Array.isArray(prev) || !Array.isArray(next) || prev.length !== next.length) return false;
	for (let i = 0; i < prev.length; i++) {
		if (!Object.is(prev[i], next[i])) return false;
	}
	return true;
}

function renderMetaContent(node, value, render) {
	const previous = metaContents.get(node);
	if (previous !== undefined && sameMetaKey(previous, value)) return;
	render();
	metaContents.set(node, value);
}

async function openStructureDialog() {
	const tab = documentTab();
	if (!state.editing || !state.doc || document.body.hasAttribute("data-busy")) return;
	if (hasPendingCanvasEdit() && !await commitPendingEdit(tab, { requireEditing: true })) return;
	if (!isForegroundDocument(tab) || !state.editing || !state.doc || document.body.hasAttribute("data-busy")) return;
	el.structureEntry.replaceChildren();
	for (const [index, structure] of (state.doc.structures || []).entries()) {
		if (structure.internal) continue;
		el.structureEntry.add(new Option(`${index + 1} · ${structure.root?.name || structure.typeId || structure.namespace}`, index));
	}
	el.structureEntry.add(new Option("新建标引", -1));
	el.structureEntry.add(new Option("导入标引", -2));
	el.structureEntry.value = String((state.doc.structures || []).findIndex(structure => !structure.internal));
	el.structureAction.value = "update";
	el.structureXMLFile.value = "";
	el.structureXML.value = "";
	refreshStructureNodes();
	el.structureDialog.showModal();
}

function refreshStructureNodes() {
	const structure = state.doc.structures?.[Number(el.structureEntry.value)];
	el.structureNodeSelect.replaceChildren();
	const append = (node, path, depth) => {
		if (node.references?.length) return;
		el.structureNodeSelect.add(new Option(`${"　".repeat(depth)}${node.name}`, JSON.stringify(path)));
		for (const [index, child] of (node.children || []).entries()) append(child, [...path, index], depth + 1);
	};
	if (structure?.root) append(structure.root, [], 0);
	refreshStructureFields();
}

async function loadStructureXML(index) {
	const sequence = ++structureXMLSequence;
	const openSeq = state.openSeq;
	el.structureXML.value = "";
	el.structureXML.disabled = true;
	el.structureSubmit.disabled = true;
	el.structureStatus.textContent = "正在读取源码";
	try {
		const xml = await callWASM("ofdgoStructureXML", index);
		if (sequence !== structureXMLSequence || openSeq !== state.openSeq || !el.structureDialog.open) return;
		el.structureXML.value = xml || "";
		el.structureStatus.textContent = "";
	} catch (err) {
		if (sequence !== structureXMLSequence || openSeq !== state.openSeq || !el.structureDialog.open) return;
		el.structureStatus.textContent = err.message;
	} finally {
		if (sequence === structureXMLSequence && openSeq === state.openSeq && el.structureDialog.open) {
			el.structureXML.disabled = el.structureSource.hidden;
			el.structureSubmit.disabled = false;
		}
	}
}

function refreshStructureFields() {
	structureXMLSequence += 1;
	const index = Number(el.structureEntry.value), importingXML = index === -2, creating = index === -1;
	const structure = state.doc.structures?.[index];
	let node = structure?.root, canBind = Boolean(structure?.canBind);
	for (const part of JSON.parse(el.structureNodeSelect.value || "[]")) {
		node = node?.children?.[part];
		canBind &&= node?.namespace === structure.root.namespace;
	}
	canBind &&= node?.name !== "ObjectRef";
	el.structureAction.querySelector('[value="bind"]').disabled = !canBind;
	if (!canBind && el.structureAction.value === "bind") el.structureAction.value = "update";
	if (!creating && !importingXML && !node && el.structureAction.value !== "updateXML") el.structureAction.value = "delete";
	for (const option of el.structureAction.options) {
		option.disabled = option.value === "bind" ? !canBind
			: !creating && !importingXML && !node && option.value !== "delete" && option.value !== "updateXML";
	}
	const action = importingXML ? "importXML" : creating ? "create" : el.structureAction.value;
	const editingXML = action === "updateXML", xmlMode = importingXML || editingXML;
	document.querySelector("#structureNodeRow").hidden = creating || importingXML || editingXML || !node;
	document.querySelector("#structureActionRow").hidden = creating || importingXML;
	document.querySelector("#structureTypeRow").hidden = !creating;
	el.structureType.value = creating ? "custom" : structure?.typeId || "";
	el.structureFields.hidden = xmlMode || action === "bind" || action === "delete";
	el.structureBinding.hidden = action !== "bind";
	el.structureSource.hidden = !xmlMode;
	el.structureXMLTypeRow.hidden = el.structureXMLNamespaceRow.hidden = !importingXML;
	el.structureXMLType.disabled = el.structureXMLNamespace.disabled = !importingXML;
	el.structureXMLFile.disabled = el.structureXML.disabled = !xmlMode;
	el.structureXMLType.required = importingXML;
	el.structureXML.required = xmlMode;
	el.structureSubmit.disabled = false;
	el.structureName.value = action === "update" ? node?.name || "" : "";
	el.structureNamespace.value = creating ? "" : node?.namespace || "";
	el.structureText.value = action === "update" ? node?.text || "" : "";
	el.structureAttributes.replaceChildren();
	el.structureReferences.replaceChildren();
	if (action === "update") for (const attr of node?.attributes || []) addStructureAttribute(attr);
	if (action === "bind") {
		const references = [...(node?.references || []), ...(node?.children || []).flatMap(child => child.references || [])];
		for (const ref of references) addStructureReference(ref);
		if (!references.length) addStructureReference();
	}
	for (const control of el.structureFields.querySelectorAll("input,textarea,button")) control.disabled = el.structureFields.hidden;
	el.structureType.disabled = !creating;
	el.structureNamespace.required = creating && !el.structureFields.hidden;
	if (importingXML) {
		el.structureXMLType.value = "custom";
		el.structureXMLNamespace.value = "";
		el.structureXMLFile.value = "";
		el.structureXML.value = "";
		el.structureStatus.textContent = "";
	} else if (editingXML) {
		el.structureXMLFile.value = "";
		loadStructureXML(index);
	} else {
		el.structureStatus.textContent = structure?.error || (action === "delete" ? "删除此节点及子节点" : "");
	}
	el.structureSubmit.textContent = ({ create: "新增", importXML: "导入", updateXML: "保存", add: "新增", update: "修改", bind: "绑定", delete: "删除" })[action];
}

function addStructureAttribute(attribute = {}) {
	const row = document.createElement("div");
	row.className = "structure-attribute";
	for (const [name, label] of [["name", "属性名称"], ["namespace", "命名空间"], ["value", "属性内容"]]) {
		const input = document.createElement("input");
		input.type = "text";
		input.name = name;
		input.value = attribute[name] || "";
		input.placeholder = label;
		input.required = name === "name";
		if (name === "value") input.className = "structure-attribute-value";
		row.append(input);
	}
	const remove = document.createElement("button");
	remove.type = "button";
	remove.className = "icon-button remove-button";
	remove.title = "删除属性";
	remove.addEventListener("click", () => row.remove());
	row.append(remove);
	el.structureAttributes.append(row);
}

function addStructureReference(reference = {}) {
	const row = document.createElement("div");
	row.className = "structure-reference";
	const page = document.createElement("select"), object = document.createElement("select"), ids = document.createElement("input");
	ids.type = "text";
	page.name = "page";
	ids.name = "ids";
	ids.value = (reference.objectIds || []).join(",");
	const refIndex = reference.pageId ? pageIndexByID(state.doc.pages, reference.pageId) : state.pageIndex;
	populatePageSelect(page, state.doc.pageCount || 0, refIndex, index => pageIDAt(state.doc, index));
	if (reference.pageId) page.value = reference.pageId;
	const remove = document.createElement("button"), add = document.createElement("button");
	for (const [button, label, text] of [[remove, "删除引用", ""], [add, "添加图元", "+"]]) {
		button.type = "button";
		button.className = button === remove ? "icon-button remove-button" : "icon-button";
		button.textContent = text;
		button.title = label;
	}
	remove.addEventListener("click", () => row.remove());
	add.addEventListener("click", () => {
		if (object.value) ids.value = [...ids.value.split(/[,\s]+/u).filter(Boolean), object.value].join(",");
	});
	for (const [label, control, button] of [["页码", page, remove], ["图元", object, add], ["顺序", ids, null]]) {
		const line = document.createElement("div"), title = document.createElement("label"), unit = document.createElement("div");
		line.className = "form-row";
		title.textContent = label;
		unit.className = "form-unit";
		unit.append(control);
		if (button) unit.append(button);
		line.append(title, unit);
		row.append(line);
	}
	el.structureReferences.append(row);
	const load = async () => {
		const value = page.value, sequence = state.openSeq;
		object.replaceChildren(new Option("读取中", ""));
		add.disabled = true;
		try {
			const index = pageIndexByID(state.doc.pages, value);
			const targets = await callWASM("ofdgoStructureObjects", index);
			if (!row.isConnected || sequence !== state.openSeq || value !== page.value) return;
			object.replaceChildren(new Option("选择", ""));
			for (const target of targets || []) object.add(new Option(`${target.id} · ${(target.text || "图元").slice(0, 60)}`, target.id));
			add.disabled = false;
		} catch (err) {
			if (!row.isConnected || sequence !== state.openSeq || value !== page.value) return;
			object.replaceChildren(new Option("读取失败", ""));
			el.structureStatus.textContent = err.message;
		}
	};
	page.addEventListener("change", () => { ids.value = ""; load(); });
	load();
}

function renderStructures() {
	const structures = state.doc?.structures || [];
	const count = structures.reduce((total, structure) => total + !structure.internal, 0);
	el.structurePanel.hidden = !count && !state.doc?.structureError && !(state.doc && state.editing);
	el.structureManage.hidden = !state.editing;
	el.structureSummary.textContent = count;
	el.structureList.replaceChildren();
	if (state.doc?.structureError) appendInfoLine(el.structureList, "错误", state.doc.structureError, "fail");
	for (const [index, structure] of structures.entries()) {
		if (structure.internal) continue;
		if (structure.root) el.structureList.append(structureNode(structure.root, index, []));
		if (structure.error) appendInfoLine(el.structureList, "错误", structure.error, "fail");
	}
}

function updateStructureControls() {
	renderMetaContent(el.structureList, [documentTab().id, state.openSeq, state.editorInfo?.revision ?? null, state.doc?.documentIndex ?? null, state.doc?.documentVersion || "", state.doc?.structures || null, state.doc?.structureError || "", state.editing], renderStructures);
	el.structureManage.disabled = !state.ready || state.exporting || document.body.hasAttribute("data-busy") || Boolean(state.doc?.detailsPending);
}

function structureNode(node, index, path) {
	const details = document.createElement("details");
	details.className = "structure-node";
	const summary = document.createElement("summary");
	summary.textContent = node.name;
	details.append(summary);
	let loaded = false;
	details.addEventListener("toggle", async () => {
		if (!details.open || loaded) return;
		loaded = true;
		const content = document.createElement("div");
		content.className = "structure-content";
		details.append(content);
		for (const attr of node.attributes || []) appendInfoLine(content, attr.name, attr.value);
		if (node.text?.trim() && !node.references?.length) appendInfoLine(content, "原文", node.text);
		const children = node.children || [];
		const references = node.references?.length || children.some(child => child.references?.length);
		for (const [i, child] of children.entries()) {
			if (!child.references?.length) content.append(structureNode(child, index, [...path, i]));
		}
		if (!references) return;
		const pending = document.createElement("div");
		pending.className = "panel-detail";
		pending.textContent = "读取中";
		content.append(pending);
		const sequence = state.openSeq;
		try {
			const targets = await callWASM("ofdgoStructureTargets", index, path);
			if (sequence !== state.openSeq || !details.isConnected) return;
			pending.remove();
			appendInfoLine(content, "原文", targets.map(target => target.text || "").join(""));
			const pages = new Map();
			for (const target of targets) {
				if (target.error) { appendInfoLine(content, "引用错误", `${target.pageId} · ${target.id}：${target.error}`, "fail"); continue; }
				const b = target.bounds;
				if (!(b.W > 0 && b.H > 0)) continue;
				const region = pages.get(target.page);
				if (region) {
					const right = Math.max(region.x + region.width, b.X + b.W), bottom = Math.max(region.y + region.height, b.Y + b.H);
					region.x = Math.min(region.x, b.X); region.y = Math.min(region.y, b.Y);
					region.width = right - region.x; region.height = bottom - region.y;
				} else pages.set(target.page, { page: target.page, x: b.X, y: b.Y, width: b.W, height: b.H });
			}
			if (pages.size) {
				const line = document.createElement("div");
				line.className = "info-line";
				const label = document.createElement("span");
				label.className = "info-label"; label.textContent = "位置";
				const links = document.createElement("span"); links.className = "info-value structure-links";
				for (const region of pages.values()) {
					const button = document.createElement("button");
					button.type = "button"; button.className = "signature-stamp-link";
					button.textContent = `第${region.page}页`;
					button.addEventListener("click", () => focusPageRegion(region, node.name));
					links.append(button);
				}
				line.append(label, links); content.append(line);
			}
		} catch (err) {
			pending.textContent = "读取失败";
			appendInfoLine(content, "错误", err.message, "fail");
			loaded = false;
			details.addEventListener("toggle", () => { if (!details.open) content.remove(); }, { once: true });
		}
	});
	return details;
}

function renderSignatures() {
	const signatures = state.doc?.signatures || [];
	const showPanel = Boolean(state.doc?.signatureError || signatures.length);
	el.signaturePanel.hidden = !showPanel;
	el.signatureList.replaceChildren();
	el.signatureSummary.textContent = signatureSummary(signatures);
	if (!showPanel) {
		return;
	}
	if (state.doc?.signatureError) {
		const empty = document.createElement("div");
		empty.className = "font-empty";
		empty.textContent = state.doc.signatureError;
		el.signatureList.append(empty);
		return;
	}
	const fragment = document.createDocumentFragment();
	const scope = documentPanelScope(state);
	const detailsState = state.signatureDetails ||= new Set();
	for (const [sigIndex, signature] of signatures.entries()) {
		const sigKey = signature.id || String(sigIndex);
		const bindDetails = (node, section) => {
			const key = `${scope}\0${sigKey}\0${section}`;
			node.open = detailsState.has(key);
			node.addEventListener("toggle", () => {
				if (node.open) detailsState.add(key);
				else detailsState.delete(key);
			});
		};
		const row = document.createElement("div");
		row.className = `signature-row ${signature.status}`;
		const head = document.createElement("div");
		head.className = "signature-head";
		const name = signatureNameNode(signature);
		const badges = document.createElement("div");
		badges.className = "signature-badges";
		badges.append(fontBadge(signature.trustedValid ? "可信" : signature.status === "valid" ? "完整" : signature.status === "invalid" ? "异常" : "未验", signature.status));
		if (state.editing) {
			const tab = documentTab(), key = documentContentKey(state);
			const remove = document.createElement("button");
			remove.className = "small-button signature-remove";
			remove.type = "button";
			remove.textContent = "移除";
			remove.disabled = el.signatureClear.disabled;
			remove.addEventListener("click", async () => {
				if (!isForegroundDocument(tab) || documentContentKey(state) !== key) return;
				if (hasPendingCanvasEdit() && !await commitPendingEdit(tab, { requireEditing: true })) return;
				if (isForegroundDocument(tab) && documentContentKey(state) === key) changeDocument("ofdgoChangeSignature", null, "remove", signature.id);
			});
			badges.append(remove);
		}
		head.append(badges, name);
		row.append(head);
		appendInfoLine(row, "签署人", signature.signer);
		appendInfoLine(row, "时间", formatDocumentTime(signature.signatureDateTime));
		appendInfoLine(row, "章名", signature.sealName);
		appendInfoLine(row, "机构", signatureAgency(signature));
		appendSignatureCheck(row, "信任", signature.certTrustChecked, signature.certTrustOK);
		appendInfoLine(row, "保护文件", signatureReferenceText(signature), signatureReferenceStatus(signature));
		appendInfoLine(row, "错误", signature.error, "fail");
		const checks = document.createElement("details");
		bindDetails(checks, "checks");
		const checksTitle = document.createElement("summary");
		checksTitle.textContent = "校验详情";
		checks.append(checksTitle);
		appendSignatureCheck(checks, "原文", signature.dataHashChecked, signature.dataHashOK);
		for (const [index, ref] of (signature.failedReferences || []).entries()) {
			appendInfoLine(checks, index === 0 ? "异常文件" : "", ref.error ? `${ref.path}：${ref.error}` : ref.path, "fail");
		}
		appendSignatureCheck(checks, "签名", signature.signedValueChecked, signature.signedValueOK);
		appendSignatureCheck(checks, "证书", signature.certChecked, signature.certOK);
		appendSignaturePolicy(checks, "证书期限", signature.certTimeChecked, signature.certTimeOK);
		appendInfoLine(checks, "信任错误", signature.certTrustError, "fail");
		appendSignaturePolicy(checks, "签署时间", signature.signatureTimeChecked, signature.signatureTimeOK);
		if (signature.type !== "Sign") {
			appendSignatureCheck(checks, "印章", signature.sealChecked, signature.sealOK);
			appendSignaturePolicy(checks, "印章匹配", signature.sealMatchChecked, signature.sealMatchOK);
			appendSignaturePolicy(checks, "印章期限", signature.sealTimeChecked, signature.sealTimeOK);
			if (signature.sealCertTimeChecked) {
				appendInfoLine(checks, "制章证书", signature.sealCertTimeOK ? "有效" : "失效", signature.sealCertTimeOK ? "ok" : "fail");
			}
		}
		appendSignatureCheck(checks, "覆盖", signature.coverageChecked, signature.coverageOK);
		appendInfoLine(checks, "覆盖错误", signature.coverageError, "fail");
		appendInfoLine(checks, "未保护", signature.uncoveredFiles?.join("、"), "fail");
		appendSignatureCheck(checks, "策略", signature.policyChecked, signature.policyOK);
		appendInfoLine(checks, "策略错误", signature.policyError, "fail");
		appendSignatureCheck(checks, "时间戳", signature.timestampChecked, signature.timestampOK);
		appendSignatureCheck(checks, "撤销", signature.revocationChecked, signature.revocationOK);
		row.append(checks);
		if (signature.timestamps?.length) {
			const details = document.createElement("details");
			bindDetails(details, "timestamps");
			const title = document.createElement("summary");
			const allTrusted = signature.timestamps.every(item => item.valid && item.certTrustChecked && item.certTrustOK);
			title.textContent = allTrusted ? "可信时戳" : "时戳详情";
			details.append(title);
			for (const timestamp of signature.timestamps) {
				const group = document.createElement("div");
				group.className = "signature-detail-group";
				const trustedTimestamp = timestamp.valid && timestamp.certTrustChecked && timestamp.certTrustOK;
				appendInfoLine(group, trustedTimestamp ? "时间" : "声明时间", formatDocumentTime(timestamp.time));
				appendInfoLine(group, "签署机构", timestamp.signer);
				appendInfoLine(group, "策略", timestamp.policyOID);
				appendInfoLine(group, "序列号", timestamp.serialNumber);
				appendSignatureCheck(group, "绑定", timestamp.bindingChecked, timestamp.bindingOK);
				appendSignatureCheck(group, "签名", timestamp.signedValueChecked, timestamp.signedValueOK);
				appendSignatureCheck(group, "信任", timestamp.certTrustChecked, timestamp.certTrustOK);
				appendSignatureCheck(group, "时效", timestamp.certTimeChecked, timestamp.certTimeOK);
				appendInfoLine(group, "错误", timestamp.error, "fail");
				details.append(group);
			}
			row.append(details);
		}
		if (signature.revocations?.length) {
			const details = document.createElement("details");
			bindDetails(details, "revocations");
			const title = document.createElement("summary");
			title.textContent = "撤销详情";
			details.append(title);
			const splitRevocation = signature.revocations.length > 1 && signature.sealSubject && signature.signSubject && signature.sealSubject !== signature.signSubject;
			for (const revocation of signature.revocations) {
				const group = document.createElement("div");
				group.className = "signature-detail-group";
				if (splitRevocation) {
					const role = revocation.subject === signature.sealSubject ? "制章证书" : revocation.subject === signature.signSubject ? "签署证书" : "";
					appendInfoLine(group, "对象", role);
				}
				appendInfoLine(group, "证书", revocation.subject);
				appendInfoLine(group, "来源", revocation.source);
				const valid = revocation.checked && revocation.ok && revocation.status === "good";
				appendInfoLine(group, "状态", !revocation.checked ? "未验" : valid ? "未撤销" : revocation.status === "revoked" ? "已撤销" : "未知", valid ? "ok" : revocation.checked ? "fail" : "");
				appendInfoLine(group, "更新", formatDocumentTime(revocation.thisUpdate));
				appendInfoLine(group, "截止", formatDocumentTime(revocation.nextUpdate));
				appendInfoLine(group, "撤销时间", formatDocumentTime(revocation.revokedAt));
				appendInfoLine(group, "错误", revocation.error, "fail");
				details.append(group);
			}
			row.append(details);
		}
		const details = document.createElement("details");
		bindDetails(details, "info");
		const title = document.createElement("summary");
		title.textContent = "签章信息";
		details.append(title);
		appendInfoLine(details, "编号", signature.id);
		appendInfoLine(details, "文档", signature.docRoot);
		appendInfoLine(details, "所属版本", signature.versionId);
		appendInfoLine(details, "算法", signature.signatureMethod);
		appendInfoLine(details, "摘要", signature.digestMethod);
		appendInfoLine(details, "证书主体", signature.signSubject);
		appendInfoLine(details, "颁发者", signature.signIssuer);
		appendInfoLine(details, "序列号", signature.signSerial);
		appendInfoLine(details, "证书期限", formatTimeRange(signature.signNotBefore, signature.signNotAfter));
		appendInfoLine(details, "章号", signature.sealId);
		appendInfoLine(details, "章图", signature.sealType);
		appendInfoLine(details, "印章版本", signature.sealVersion ? `v${signature.sealVersion}` : "");
		appendInfoLine(details, "制章时间", formatDocumentTime(signature.sealCreateTime));
		appendInfoLine(details, "印章期限", formatTimeRange(signature.sealValidStart, signature.sealValidEnd));
		appendInfoLine(details, "制章证书", signature.sealSubject);
		appendInfoLine(details, "制章期限", formatTimeRange(signature.sealNotBefore, signature.sealNotAfter));
		appendInfoLine(details, "印章厂商", signature.sealVendor);
		appendInfoLine(details, "组件版本", signature.version);
		row.append(details);
		fragment.append(row);
	}
	el.signatureList.append(fragment);
}

function signatureSummary(signatures) {
	if (!signatures.length) {
		return "0";
	}
	const invalid = signatures.filter((signature) => signature.status === "invalid").length;
	const unchecked = signatures.filter((signature) => signature.status === "unchecked").length;
	const parts = [String(signatures.length)];
	if (invalid) {
		parts.push(`异常 ${invalid}`);
	}
	if (unchecked) {
		parts.push(`未验 ${unchecked}`);
	}
	return parts.length > 1 ? parts.join(" · ") : `${signatures.every(signature => signature.trustedValid) ? "可信" : "完整"} ${signatures.length}`;
}

function signatureNameNode(signature) {
	const stamps = (signature.docIndex || 0) === (state.doc?.documentIndex || 0) ? signature.stamps || [] : [];
	const name = document.createElement("div");
	name.className = "signature-name";
	if (!stamps.length) {
		name.textContent = "签名";
		return name;
	}
	const button = document.createElement("button");
	button.type = "button";
	button.className = "info-name-button";
	button.textContent = "签名";
	button.addEventListener("click", () => focusPageRegion(stamps[0], "签名"));
	name.append(button, signatureStampGroup(stamps));
	return name;
}

function signatureStampGroup(stamps) {
	const group = document.createElement("span");
	group.className = "signature-stamp-group";
	for (const [index, stamp] of stamps.entries()) {
		const item = document.createElement("span");
		item.className = "signature-stamp-item";
		const button = document.createElement("button");
		button.type = "button";
		button.className = "signature-stamp-link";
		button.textContent = `第${index + 1}处`;
		button.addEventListener("click", () => focusPageRegion(stamp, "签名"));
		item.append(index === 0 ? "（" : "", button, index === stamps.length - 1 ? "）" : "、");
		group.append(item);
	}
	return group;
}

function signatureAgency(signature) {
	if (signature.company && signature.provider) {
		return `${signature.company} · ${signature.provider}`;
	}
	return signature.company || signature.provider || "";
}

function signatureReferenceText(signature) {
	const passed = signature.referencePassed || 0;
	const count = signature.referenceCount || 0;
	if (!count) {
		return "失败 0 / 0";
	}
	const status = signatureReferenceStatus(signature);
	return `${status === "ok" ? "通过" : status === "fail" ? "失败" : "未验"} ${passed} / ${count}`;
}

function signatureReferenceStatus(signature) {
	const count = signature.referenceCount || 0;
	if (signature.digestOK === false || !count || signature.failedReferences?.length) {
		return "fail";
	}
	if (signature.referencePassed < signature.referenceChecked) {
		return "fail";
	}
	return signature.referenceChecked === count ? "ok" : "";
}

function formatDocumentTime(value) {
	const raw = String(value || "").trim();
	if (!raw) {
		return "";
	}
	const text = raw.replace(/^(\d{4})(\d{2})(\d{2})(\d{2})(\d{2})(\d{2})(\.\d+)?([Zz]|[+-]\d{2}:?\d{2})?$/, "$1-$2-$3 $4:$5:$6$7$8").replace(/^(\d{4}-\d{2}-\d{2})[Tt](\d{2}:\d{2}:\d{2})/, "$1 $2");
	if (/^0001[-/]0?1[-/]0?1(?: 0{1,2}:00:00(?:\.0+)?(?:[Zz]|[+-]00:?00)?)?$/.test(text)) {
		return "";
	}
	const match = text.match(/^(\d{4})-(\d{2})-(\d{2}) (\d{2}):(\d{2}):(\d{2})(\.\d+)?([Zz]|([+-])(\d{2}):?(\d{2}))$/);
	if (!match) {
		return text;
	}
	const year = Number(match[1]), month = Number(match[2]), day = Number(match[3]);
	const hour = Number(match[4]), minute = Number(match[5]), second = Number(match[6]);
	const tzHour = match[10] ? Number(match[10]) : 0, tzMin = match[11] ? Number(match[11]) : 0;
	if (month < 1 || month > 12 || day < 1 || day > 31 || hour > 23 || minute > 59 || second > 59 || tzHour > 23 || tzMin > 59) {
		return text;
	}
	const frac = match[7] ? `.${match[7].slice(1, 4).padEnd(3, "0")}` : "";
	const tz = match[8].toUpperCase().replace(/^([+-]\d{2})(\d{2})$/, "$1:$2");
	const date = new Date(`${match[1]}-${match[2]}-${match[3]}T${match[4]}:${match[5]}:${match[6]}${frac}${tz}`);
	const offsetMinutes = match[9] ? (match[9] === "+" ? 1 : -1) * (tzHour * 60 + tzMin) : 0;
	const check = new Date(date.getTime() + offsetMinutes * 60000);
	if (Number.isNaN(date.getTime()) || check.getUTCFullYear() !== year || check.getUTCMonth() + 1 !== month || check.getUTCDate() !== day || check.getUTCHours() !== hour || check.getUTCMinutes() !== minute || check.getUTCSeconds() !== second) {
		return text;
	}
	const pad = n => String(n).padStart(2, "0");
	return `${String(date.getFullYear()).padStart(4, "0")}-${pad(date.getMonth() + 1)}-${pad(date.getDate())} ${pad(date.getHours())}:${pad(date.getMinutes())}:${pad(date.getSeconds())}`;
}

function formatTimeRange(start, end) {
	const from = formatDocumentTime(start), to = formatDocumentTime(end);
	if (from && to) {
		return `${from} ~ ${to}`;
	}
	return from || to;
}

function appendInfoLine(row, label, value, status = "") {
	if (!value && value !== 0) {
		return;
	}
	const line = document.createElement("div");
	line.className = status ? `info-line ${status}` : "info-line";
	const key = document.createElement("span");
	key.className = "info-label";
	key.textContent = label;
	const text = document.createElement("span");
	text.className = "info-value";
	text.textContent = String(value);
	line.append(key, text);
	row.append(line);
}

function appendSignatureCheck(row, label, checked, ok) {
	appendInfoLine(row, label, checked ? ok ? "通过" : "失败" : "未验", checked ? ok ? "ok" : "fail" : "");
}

function appendSignaturePolicy(row, label, checked, ok) {
	if (!checked) {
		return;
	}
	appendSignatureCheck(row, label, checked, ok);
}

async function focusPageRegion(region, label, alignment = "center") {
	const pageIndex = region.page - 1;
	if (!state.doc || pageIndex < 0 || document.body.hasAttribute("data-busy")) {
		return;
	}
	const tab = documentTab();
	if (hasPendingCanvasEdit() && !await commitPendingEdit(tab)) return;
	if (!isForegroundDocument(tab) || !state.doc || pageIndex < 0 || pageIndex >= state.doc.pageCount || document.body.hasAttribute("data-busy")) {
		return;
	}
	const navigationState = state;
	const sessionSeq = state.sessionSeq;
	const openSeq = state.openSeq;
	const navigation = navigationState.pageNavigation = { openSeq, index: pageIndex };
	let landed = false;
	try {
		if (!await pageView.renderPage(pageIndex, { fit: false, scroll: false, navigation })) {
			return;
		}
		if (!isForegroundDocument(tab) || navigationState !== state || sessionSeq !== state.sessionSeq || openSeq !== state.openSeq || pageIndex !== state.pageIndex || state.pageNavigation !== navigation) {
			return;
		}
		if (!state.editing && (label === "注解" || state.pageCache.get(pageIndex)?.textDeferred)) {
			await pageView.hydratePageText(pageIndex, { immediate: true, sync: true });
			if (!isForegroundDocument(tab) || navigationState !== state || sessionSeq !== state.sessionSeq || openSeq !== state.openSeq || pageIndex !== state.pageIndex || state.pageNavigation !== navigation) {
				return;
			}
		}
		await nextFrame();
		if (!isForegroundDocument(tab) || navigationState !== state || sessionSeq !== state.sessionSeq || openSeq !== state.openSeq || pageIndex !== state.pageIndex || state.pageNavigation !== navigation) {
			return;
		}
		if (!highlightPageRegion(region, alignment)) {
			pageView.scrollToPage(pageIndex);
		}
		landed = true;
		if (label === "注解") {
			const shell = pageView.pageShell(pageIndex);
			const surface = shell?._surface || shell?.querySelector(":scope > .page-surface");
			if (surface?.dataset.hasNotes === "1") {
				for (const note of surface.querySelectorAll(":scope > .annotation-note")) {
					if (note.dataset.annotationId !== String(region.id)) continue;
					window.clearTimeout(note.locateTimer);
					note.classList.add("located");
					locatedAnnotationNotes.add(note);
					note.locateTimer = window.setTimeout(() => {
						note.locateTimer = 0;
						note.classList.remove("located");
						locatedAnnotationNotes.delete(note);
					}, 1800);
				}
			}
		}
		setStatus(`已定位${label}（第${region.page}页）`);
	} finally {
		if (navigationState.pageNavigation === navigation) {
			if (!landed || navigationState !== state || openSeq !== state.openSeq || pageIndex !== state.pageIndex) navigationState.pageNavigation = null;
			else Object.assign(navigation, { top: state.pageWindow ? pageView.pageWindowTop(state.pageWindow) : el.viewerPanel.scrollTop, left: el.viewerPanel.scrollLeft });
		}
	}
}

function highlightPageRegion(region, alignment = "center") {
	clearRegionHighlights();
	const pageIndex = region.page - 1;
	const shell = pageView.pageShell(pageIndex);
	if (!shell || !(region.width > 0 && region.height > 0)) {
		return false;
	}
	const mark = document.createElement("div");
	mark.className = "region-highlight";
	mark.style.left = `${region.x * MM_TO_PX}px`;
	mark.style.top = `${region.y * MM_TO_PX}px`;
	mark.style.width = `${region.width * MM_TO_PX}px`;
	mark.style.height = `${region.height * MM_TO_PX}px`;
	const surface = shell._surface || shell.querySelector(":scope > .page-surface");
	surface.append(mark);
	activeRegionMarks.add(mark);
	const box = mark.getBoundingClientRect(), viewer = el.viewerPanel.getBoundingClientRect();
	if (alignment === "center" || box.top < viewer.top || box.bottom > viewer.top + el.viewerPanel.clientHeight) {
		pageView.scrollViewerBy(box.top + box.height / 2 - viewer.top - el.viewerPanel.clientHeight / 2);
	}
	if (box.left < viewer.left || box.right > viewer.left + el.viewerPanel.clientWidth) {
		el.viewerPanel.scrollLeft += box.left + box.width / 2 - viewer.left - el.viewerPanel.clientWidth / 2;
	}
	mark.removeTimer = window.setTimeout(() => {
		mark.removeTimer = 0;
		activeRegionMarks.delete(mark);
		mark.remove();
	}, 1800);
	return true;
}

function clearSurfaceOverlays(surface, removeDom = false) {
	if (!surface) return;
	if (surface._noteHoverFrame) {
		cancelAnimationFrame(surface._noteHoverFrame);
		surface._noteHoverFrame = 0;
	}
	surface.onpointerdown = surface.onpointermove = surface.onpointerleave = null;
	surface._layoutNotes = null;
	if (surface.dataset.hasNotes === "1" || locatedAnnotationNotes.size) {
		for (const note of surface.querySelectorAll(":scope > .annotation-note")) {
			window.clearTimeout(note.locateTimer);
			note.locateTimer = 0;
			locatedAnnotationNotes.delete(note);
			if (removeDom) note.remove();
		}
		delete surface.dataset.hasNotes;
	}
	if (surface.dataset.hasSearchMark === "1" || searchMarkedSurfaces.has(surface)) {
		if (removeDom) {
			for (const mark of surface.querySelectorAll(":scope > .search-highlight")) mark.remove();
		}
		delete surface.dataset.hasSearchMark;
		searchMarkedSurfaces.delete(surface);
	}
	if (activeRegionMarks.size) {
		for (const mark of surface.querySelectorAll(":scope > .region-highlight")) {
			window.clearTimeout(mark.removeTimer);
			mark.removeTimer = 0;
			activeRegionMarks.delete(mark);
			if (removeDom) mark.remove();
		}
	}
}

function clearRegionHighlights() {
	if (locatedAnnotationNotes.size) {
		for (const note of locatedAnnotationNotes) {
			window.clearTimeout(note.locateTimer);
			note.locateTimer = 0;
			note.classList.remove("located");
		}
		locatedAnnotationNotes.clear();
	}
	if (activeRegionMarks.size) {
		for (const mark of activeRegionMarks) {
			window.clearTimeout(mark.removeTimer);
			mark.removeTimer = 0;
			mark.remove();
		}
		activeRegionMarks.clear();
	}
}

function layoutAnnotationNote(entry, page, scale, rotation) {
	const factor = entry.noZoom ? 1 / Math.max(0.1, scale || 1) : 1;
	const size = 22 * factor / MM_TO_PX;
	const rot = entry.noRotate ? ((rotation % 360) + 360) % 360 : 0;
	let dxMin = -size, dxMax = 0, dyMin = 0, dyMax = size;
	if (rot === 90) { dxMin = 0; dxMax = size; dyMin = 0; dyMax = size; }
	else if (rot === 180) { dxMin = 0; dxMax = size; dyMin = -size; dyMax = 0; }
	else if (rot === 270) { dxMin = -size; dxMax = 0; dyMin = -size; dyMax = 0; }
	const minX = Math.max(0, -dxMin), maxX = Math.min(page.width, page.width - dxMax);
	const minY = Math.max(0, -dyMin), maxY = Math.min(page.height, page.height - dyMax);
	const anchorX = minX <= maxX ? Math.max(minX, Math.min(maxX, entry.region.x + entry.region.width)) : page.width / 2;
	const anchorY = minY <= maxY ? Math.max(minY, Math.min(maxY, entry.region.y)) : page.height / 2;
	const left = `${anchorX * MM_TO_PX}px`, top = `${anchorY * MM_TO_PX}px`;
	if (entry.left !== left) { entry.note.style.left = left; entry.left = left; }
	if (entry.top !== top) { entry.note.style.top = top; entry.top = top; }
	return { x: anchorX + dxMin, y: anchorY + dyMin, width: size, height: size };
}

function showAnnotationDetail(annotation) {
	if (state.editing || document.body.hasAttribute("data-busy")) return;
	el.annotationDetail.replaceChildren();
	el.annotationFields.hidden = el.annotationSubmit.hidden = true;
	el.annotationDetail.hidden = false;
	el.annotationStatus.textContent = "";
	el.annotationClose.textContent = "关闭";
	el.annotationNoteTitle.textContent = "注解详情";
	const content = document.createElement("div");
	content.textContent = annotation.remark;
	el.annotationDetail.append(content);
	appendInfoLine(el.annotationDetail, "作者", annotation.creator);
	appendInfoLine(el.annotationDetail, "时间", formatDocumentTime(annotation.lastModDate));
	el.annotationNote.showModal();
}

function mountAnnotationNotes(index, surface, annotations) {
	if (surface._noteHoverFrame) {
		cancelAnimationFrame(surface._noteHoverFrame);
		surface._noteHoverFrame = 0;
	}
	if (surface.dataset.hasNotes === "1") {
		for (const note of surface.querySelectorAll(":scope > .annotation-note")) {
			window.clearTimeout(note.locateTimer);
			note.locateTimer = 0;
			locatedAnnotationNotes.delete(note);
			note.remove();
		}
		delete surface.dataset.hasNotes;
	}
	surface.onpointerdown = surface.onpointermove = surface.onpointerleave = null;
	surface._layoutNotes = null;
	if (!state.renderAnnotations || !annotations?.length) return;
	const page = state.doc.pages[index];
	const initialScale = pageView.pageScale(page);
	const notes = [];
	for (const annotation of annotations) {
		if (!annotation.visible || annotationKind(annotation) === "Link" || annotation.page !== index + 1 || !annotation.remark?.trim()) continue;
		const bounds = annotation.bounds;
		const region = !bounds ? annotation : bounds.W > 0 && bounds.H > 0
			? {x: bounds.X, y: bounds.Y, width: bounds.W, height: bounds.H, contours: annotation.contours || []}
			: {x: annotation.x, y: annotation.y, width: 22 / MM_TO_PX, height: 22 / MM_TO_PX, contours: []};
		const note = document.createElement("button");
		note.type = "button";
		note.className = "annotation-note";
		note.dataset.annotationId = annotation.id;
		note.classList.toggle("no-zoom", !!annotation.noZoom);
		note.classList.toggle("no-rotate", !!annotation.noRotate);
		note.style.setProperty("--surface-scale", String(initialScale));
		note.style.setProperty("--surface-rotation", `${state.rotation}deg`);
		note.textContent = "\u24d8";
		note.title = "查看注解";
		note.addEventListener("click", () => showAnnotationDetail(annotation));
		surface.append(note);
		const entry = { note, region, annotation, noZoom: Boolean(annotation.noZoom), noRotate: Boolean(annotation.noRotate), left: "", top: "" };
		layoutAnnotationNote(entry, page, initialScale, state.rotation);
		notes.push(entry);
	}
	if (!notes.length) return;
	surface.dataset.hasNotes = "1";
	surface._layoutNotes = () => {
		const scale = pageView.pageScale(page);
		for (const entry of notes) layoutAnnotationNote(entry, page, scale, state.rotation);
	};
	let pendingPointer = null;
	const hitTestNotes = (clientX, clientY, target) => {
		const rect = surface.getBoundingClientRect();
		if (!(rect.width > 0 && rect.height > 0)) return [];
		const scale = pageView.pageScale(page);
		const point = pagePoint(clientX, clientY, rect, page, state.rotation);
		const overAction = Boolean(target?.closest?.(".page-link, .page-media"));
		return notes.map(entry => {
			const icon = layoutAnnotationNote(entry, page, scale, state.rotation);
			const overNote = target === entry.note || (point.x >= icon.x && point.x <= icon.x + icon.width && point.y >= icon.y && point.y <= icon.y + icon.height);
			return !overAction && (overNote || canvasEditor.contains(entry.region, point));
		});
	};
	surface.onpointermove = event => {
		if (event.pointerType === "touch" || state.editing) return;
		pendingPointer = { clientX: event.clientX, clientY: event.clientY, target: event.target };
		if (surface._noteHoverFrame) return;
		surface._noteHoverFrame = requestAnimationFrame(() => {
			surface._noteHoverFrame = 0;
			const pointer = pendingPointer;
			pendingPointer = null;
			if (!pointer || state.editing || !surface.isConnected) return;
			const hovered = hitTestNotes(pointer.clientX, pointer.clientY, pointer.target);
			notes.forEach(({ note }, i) => note.classList.toggle("active", Boolean(hovered[i])));
		});
	};
	surface.onpointerdown = event => {
		if (event.pointerType !== "touch" || state.editing || state.panMode || document.body.hasAttribute("data-busy")) return;
		if (event.target?.closest?.(".annotation-note, .page-link, .page-media")) return;
		const hovered = hitTestNotes(event.clientX, event.clientY, event.target);
		const hitIndex = hovered.findIndex(Boolean);
		if (hitIndex >= 0 && notes[hitIndex].note.classList.contains("active")) {
			showAnnotationDetail(notes[hitIndex].annotation);
			return;
		}
		notes.forEach(({ note }, i) => note.classList.toggle("active", i === hitIndex));
	};
	surface.onpointerleave = () => {
		pendingPointer = null;
		if (surface._noteHoverFrame) {
			cancelAnimationFrame(surface._noteHoverFrame);
			surface._noteHoverFrame = 0;
		}
		for (const { note } of notes) note.classList.remove("active");
	};
}

function updateDocumentFontControls() {
	const fonts = state.doc?.fonts || [];
	const visible = Boolean(state.doc && state.editing);
	const busy = !state.ready || state.exporting || document.body.hasAttribute("data-busy") || Boolean(state.doc?.detailsPending);
	const multi = (state.doc?.documents?.length || 1) > 1;
	el.embedAllFontsButton.hidden = !visible;
	el.externalizeAllFontsButton.hidden = !visible;
	el.embedAllFontsButton.disabled = !visible || busy || (!multi && !fonts.some(font => !font.embedded));
	el.externalizeAllFontsButton.disabled = !visible || busy || (!multi && !fonts.some(font => font.embedded));
}

async function processAllFonts(mode) {
	const tab = documentTab();
	if (tab.fontTask || !state.editing || !state.doc || document.body.hasAttribute("data-busy")) return;
	if (hasPendingCanvasEdit() && !await commitPendingEdit(tab, { requireEditing: true })) return;
	if (!isForegroundDocument(tab) || tab.fontTask || !state.editing || !state.doc || document.body.hasAttribute("data-busy")) return;
	const openSeq = state.openSeq;
	if (mode === 1) {
		if (!nativeHost && fontManager.canReadLocal()) {
			tab.fontTask = true;
			setBusy(true, fontManager.catalogLoaded ? "正在匹配字体" : "正在请求授权", 12, fontManager.catalogLoaded ? STATUS.fonts : "正在请求授权", tab);
			try {
				const available = fontManager.catalogLoaded ? fontManager.catalog : await fontManager.queryLocal();
				if (!tab.closed && isForegroundDocument(tab) && openSeq === state.openSeq && state.editing && state.doc) {
					const loaded = await loadDocumentLocalFonts(available, openSeq, tab, true);
					if ((loaded || tab.configurePending) && !tab.closed && isForegroundDocument(tab) && openSeq === state.openSeq && state.editing && state.doc) {
						const fonts = await fontManager.files(fontManager.records());
						if (!tab.closed && isForegroundDocument(tab) && openSeq === state.openSeq && state.editing && state.doc) {
							await callTabWASM(tab, "ofdgoConfigure", fonts, state.renderAnnotations);
							tab.configurePending = false;
						} else if (!tab.closed) {
							tab.configurePending = true;
						}
					}
				}
			} catch (err) {
				tab.status = err?.name === "NotAllowedError" ? "系统字体未授权" : err?.name === "SecurityError" ? "点击系统字体可自动匹配" : String(err.message || err);
				if (isForegroundDocument(tab)) setStatus(tab.status);
			} finally {
				tab.fontTask = false;
				setBusy(false, "", 0, "", tab);
			}
		} else {
			await requestLocalFontsBeforeOpen();
		}
		if (!isForegroundDocument(tab) || openSeq !== state.openSeq || !state.editing || !state.doc || document.body.hasAttribute("data-busy")) return;
	}
	state.fontProcessMode = mode;
	try {
		await changeDocument("ofdgoProcessFonts", null, mode);
		if (!isForegroundDocument(tab)) return;
		const list = state.fontProcessResult;
		const action = mode === 2 ? "外置" : "嵌入";
		if (list) {
			const changed = list.filter(item => item.changed).length;
			const skipped = list.length - changed;
			if (changed) setStatus(skipped ? `已${action}${changed}个字体，跳过${skipped}项` : `已${action}${changed}个字体`);
			else if (skipped) {
				const reason = list.find(item => item.reason)?.reason;
				setStatus(`${action}未变更（跳过${skipped}项${reason ? `：${fontBindingError(reason)}` : ""}）`);
			} else setStatus("暂无可处理的字体");
		}
		renderDocumentFonts();
	} finally {
		tab.state.fontProcessMode = 0;
		if (isForegroundDocument(tab)) updateDocumentFontControls();
	}
}

function renderDocumentFonts() {
	const fonts = state.doc?.fonts || [];
	const previous = new Map([...el.docFontList.children].filter(row => row.font).map(row => [row.font.id, row]));
	el.docFontSummary.textContent = fontSummary(fonts);
	updateDocumentFontControls();
	if (!fonts.length) {
		const empty = document.createElement("div");
		empty.className = "font-empty";
		empty.textContent = "暂无字体";
		el.docFontList.replaceChildren(empty);
		return;
	}
	const rows = [];
	for (const font of fonts) {
		const resultText = fontResult(font), metaText = fontMeta(font);
		const signature = JSON.stringify([font.status, font.embedded, font.fontName, font.familyName, font.id, resultText, metaText, state.editing]);
		const cached = previous.get(font.id);
		if (cached?.fontSignature === signature) {
			cached.font = font;
			rows.push(cached);
			continue;
		}
		const row = document.createElement("div");
		row.font = font;
		row.fontSignature = signature;
		row.className = `doc-font-row ${font.status || "missing"}`;
		const head = document.createElement("div");
		head.className = "doc-font-head";
		const name = document.createElement("div");
		name.className = "doc-font-name";
		name.textContent = font.fontName || font.familyName || font.id || "-";
		const badges = document.createElement("div");
		badges.className = "doc-font-badges";
		badges.append(fontBadge(statusText(font.status), font.status || "missing"));
		if (font.embedded && font.status !== "embedded") {
			badges.append(fontBadge("内嵌", "embedded"));
		}
		head.append(badges, name);
		if (state.editing) {
			const action = document.createElement("button");
			action.type = "button";
			action.className = "small-button font-binding-action";
			action.textContent = font.embedded ? "外置" : "嵌入";
			action.addEventListener("click", async () => {
				const tab = documentTab(), id = row.font?.id;
				if (hasPendingCanvasEdit() && !await commitPendingEdit(tab, { requireEditing: true })) return;
				const current = state.doc?.fonts?.find(value => value.id === id) || row.font;
				if (isForegroundDocument(tab) && current) openFontBinding(current);
			});
			head.append(action);
		}
		row.append(head);
		appendFontDetail(row, metaText);
		appendFontDetail(row, resultText);
		rows.push(row);
	}
	const retained = new Set(rows);
	for (const row of [...el.docFontList.children]) if (!retained.has(row)) row.remove();
	rows.forEach((row, index) => {
		if (el.docFontList.children[index] !== row) el.docFontList.insertBefore(row, el.docFontList.children[index] || null);
	});
}

async function openFontBinding(font) {
	if (!state.editing || document.body.hasAttribute("data-busy")) return;
	if (!font.embedded && font.status === "matched") {
		await changeDocument("ofdgoChangeFontBinding", null, font.id, 1);
		return;
	}
	fontBinding.font = font;
	fontBinding.sequence++;
	fontBindingElements.Form.inert = false;
	fontBinding.choices = fontManager.editorFonts().filter(choice => !choice.disabled);
	fontBindingElements.Title.textContent = font.embedded ? "外置字体" : "嵌入字体";
	fontBindingElements.Name.textContent = font.fontName || font.familyName || font.id;
	fontBindingElements.SourceRow.hidden = font.embedded;
	fontBindingElements.Source.disabled = font.embedded;
	const sourceFragment = document.createDocumentFragment();
	sourceFragment.append(new Option("选择", ""));
	for (let i = 0; i < fontBinding.choices.length; i++) {
		const choice = fontBinding.choices[i];
		sourceFragment.append(new Option(choice.fullName || choice.name, String(i)));
	}
	sourceFragment.append(new Option("添加", "file"));
	fontBindingElements.Source.replaceChildren(sourceFragment);
	fontBindingElements.Hint.hidden = !font.embedded;
	fontBindingElements.Status.textContent = "";
	fontBindingElements.Submit.textContent = font.embedded ? "外置" : "嵌入";
	fontBindingElements.Panel.showModal();
}

function fontBindingError(message) {
	if (/requires the original font/.test(message)) return "字形编号需匹配原字体";
	if (/non-character glyph|private character|index-encoded/.test(message)) return "字形映射无法外置";
	if (/unsupported content/.test(message)) return "扩展引用无法确认";
	if (/does not permit/.test(message)) return "字体不允许嵌入";
	if (/no glyph|glyph is unavailable/.test(message)) return "字体缺少所需字形";
	if (/unavailable|not found|no name/.test(message)) return "匹配字体不可用";
	return message;
}

function appendFontDetail(row, text) {
	if (!text) {
		return;
	}
	const detail = document.createElement("div");
	detail.className = "doc-font-detail";
	detail.textContent = text;
	detail.title = text;
	row.append(detail);
}

function fontBadge(text, status) {
	const badge = document.createElement("span");
	badge.className = `font-badge ${status}`;
	badge.textContent = text;
	return badge;
}

function fontSummary(fonts) {
	if (!fonts.length) {
		return "0";
	}
	const missing = fonts.filter((font) => font.status === "missing").length;
	const fallback = fonts.filter((font) => font.status === "fallback").length;
	const parts = [String(fonts.length)];
	if (missing) {
		parts.push(`缺失 ${missing}`);
	}
	if (fallback) {
		parts.push(`回退 ${fallback}`);
	}
	return parts.join(" · ");
}

function pageStatus(index, pageCount) {
	return `第 ${index + 1} / ${pageCount} 页`;
}

function statusText(status) {
	switch (status) {
	case "pending":
		return "待查";
	case "embedded":
		return "内嵌";
	case "matched":
		return "匹配";
	case "fallback":
		return "回退";
	default:
		return "缺失";
	}
}

function fontResult(font) {
	const parts = [];
	if (font.matched) {
		parts.push(font.embedded || font.status === "embedded" ? `内嵌 ${font.matched}` : `匹配 ${font.matched}`);
	}
	if (font.matchedFace?.fullName) {
		parts.push(font.matchedFace.fullName);
		if (font.matchedFace.index > 0) parts.push(`索引 ${font.matchedFace.index}`);
	}
	if (font.detail) {
		parts.push(font.detail);
	}
	return parts.join(" · ");
}

function fontMeta(font) {
	const parts = [];
	if (font.familyName && font.familyName !== font.fontName) {
		parts.push(`字族 ${font.familyName}`);
	}
	if (font.charset) {
		parts.push(`字集 ${font.charset}`);
	}
	return parts.join(" · ");
}

function updateInvoiceControl(disabled) {
	const doc = state.doc, openSeq = state.openSeq;
	el.invoiceButton.disabled = disabled;
	el.invoiceButton.hidden = !doc || !state.editing;
	if (!doc || state.editing) return;
	if (doc.hasInvoiceCandidates === false) {
		el.invoiceButton.hidden = true;
		return;
	}
	let cached = invoiceDocuments.get(doc);
	if (cached?.openSeq !== openSeq) cached = null;
	if (!cached && !disabled) {
		cached = {openSeq, available: false, data: null};
		invoiceDocuments.set(doc, cached);
		callWASM("ofdgoInvoices", wasmCallOptions({ priority: 7, background: true })).then(data => {
			cached.data = data;
			cached.available = !!(data.report?.invoices?.length || data.report?.issues?.some(issue => issue.code !== "missing-data"));
		}).catch(() => { cached.available = true; }).finally(() => {
			if (state.doc === doc && state.openSeq === openSeq) updateDocumentControls();
		});
	}
	el.invoiceButton.hidden = !cached?.available;
}

function updateDocumentControls() {
	const count = state.doc?.documents?.length || 0, index = managedDocumentIndex(), manager = state.documentManagement;
	const busy = document.body.hasAttribute("data-busy");
	const disabled = !state.doc || !state.ready || state.exporting || busy;
	el.printButton.disabled = disabled;
	el.documentManageButton.hidden = !state.editing;
	el.documentManageButton.disabled = disabled || state.saving;
	resourceElements.ManageButton.disabled = disabled;
	settingsElements.Button.disabled = disabled;
	updateInvoiceControl(disabled);
	updateResourceControls();
	el.documentRow.hidden = !count || !state.editing && count < 2;
	el.documentSelect.disabled = disabled || state.saving;
	const actionsDisabled = disabled || state.saving || !state.editing || Boolean(manager?.loading || manager?.failed);
	el.documentList.inert = busy || Boolean(manager?.loading);
	el.documentAddButton.disabled = actionsDisabled;
	el.documentImportButton.disabled = actionsDisabled;
	el.infoButton.disabled = disabled || !state.editing || Boolean(manager && !manager.entries);
	el.documentDeleteButton.disabled = actionsDisabled || count <= 1;
	el.documentUpButton.disabled = actionsDisabled || index === 0;
	el.documentDownButton.disabled = actionsDisabled || index >= count - 1;
	updateVersionControls();
}

function updateEditorPageButtons() {
	const pagesDisabled = !state.editing || !state.ready || state.exporting;
	el.insertTextButton.disabled = el.insertImageButton.disabled = pagesDisabled || !pageCan("insert");
	el.addPageButton.disabled = pagesDisabled;
	const selectedPages = state.editing ? selectedPageIndexes() : [state.pageIndex];
	const selectionDisabled = pagesDisabled || !selectedPages.length;
	el.batchPagesButton.disabled = selectionDisabled;
	el.copyPageButton.disabled = selectionDisabled || selectedPages.some(index => !pageCan("copy", index));
	el.pageSettingsButton.disabled = selectionDisabled || selectedPages.some(index => !pageCan("resize", index));
	el.deletePageButton.disabled = selectionDisabled || selectedPages.some(index => !pageCan("delete", index)) || selectedPages.length >= state.doc?.pageCount;
	const moveDisabled = selectionDisabled || selectedPages.some(index => !pageCan("move", index));
	el.movePagePrevButton.disabled = moveDisabled || selectedPages[0] === 0;
	el.movePageNextButton.disabled = moveDisabled || selectedPages.at(-1) === state.doc?.pageCount - 1;
}

function updatePageNavigationControls(skipEditorPages = false) {
	const hasDoc = Boolean(state.doc);
	const pageCount = hasDoc ? state.doc.pageCount : 0;
	const groupStart = hasDoc ? pageView.pageGroupStart() : 0;
	el.prevButton.disabled = !hasDoc || groupStart === 0;
	el.nextButton.disabled = !hasDoc || groupStart + state.pageLayout >= pageCount;
	el.pageInput.disabled = !hasDoc;
	const maxText = String(pageCount || 1);
	if (el.pageInput.max !== maxText) el.pageInput.max = maxText;
	const pageText = String(hasDoc ? state.pageIndex + 1 : 0);
	if (el.pageInput.value !== pageText) el.pageInput.value = pageText;
	const totalText = String(pageCount);
	if (el.pageTotal.textContent !== totalText) el.pageTotal.textContent = totalText;
	const digits = maxText.length;
	if (digits !== lastPageDigits) {
		lastPageDigits = digits;
		el.pageControl.style.setProperty("--page-width", `${digits + 0.5}ch`);
	}
	if (state.editing && !skipEditorPages) {
		updateEditorPageButtons();
	}
}

function updateZoomControls() {
	const hasDoc = Boolean(state.doc);
	const activeScale = hasDoc ? pageView.pageScale(pageView.currentPageInfo()) : state.scale;
	el.zoomLabel.textContent = `${Math.round(activeScale * 100)}%`;
	el.zoomOutButton.disabled = !hasDoc || activeScale <= 0.2 + 1e-6;
	el.zoomInButton.disabled = !hasDoc || activeScale >= 4 - 1e-6;
	el.fitButton.setAttribute("data-pressed", String(hasDoc && state.fitMode === "width"));
	el.fitHeightButton.setAttribute("data-pressed", String(hasDoc && state.fitMode === "height"));
}

function updateControls(options = {}) {
	if (!options.light) {
		renderSecurity();
		updateStructureControls();
	}
	updateDocumentFontControls();
	const hasDoc = Boolean(state.doc);
	el.newButton.disabled = workspace.closing;
	el.closeButton.disabled = !(hasDoc || documentTab().opening || documentTab().error) || workspace.closing;
	updateDocumentControls();
	updateDisplayControls();
	updateEditorTools();
	updatePageNavigationControls(true);
	const pageCount = state.doc ? state.doc.pageCount : 0;
	const activeScale = hasDoc ? pageView.pageScale(pageView.currentPageInfo()) : state.scale;
	el.zoomOutButton.disabled = !hasDoc || activeScale <= 0.2 + 1e-6;
	el.zoomInButton.disabled = !hasDoc || activeScale >= 4 - 1e-6;
	el.fitButton.disabled = !hasDoc;
	el.fitHeightButton.disabled = !hasDoc;
	el.rotateButton.disabled = !hasDoc;
	el.panButton.disabled = !hasDoc;
	el.continuousButton.disabled = !hasDoc;
	el.pageLayoutButton.disabled = pageCount < 2 || document.body.hasAttribute("data-busy");
	el.pageLayoutButton.textContent = state.pageLayoutPreference === 1 ? "单页" : "双页";
	el.pageLayoutButton.dataset.short = state.pageLayoutPreference === 1 ? "单" : "双";
	el.fitButton.setAttribute("data-pressed", String(hasDoc && state.fitMode === "width"));
	el.fitHeightButton.setAttribute("data-pressed", String(hasDoc && state.fitMode === "height"));
	updateAnnotationButton();
	el.outputCompression.disabled = !hasDoc || state.exporting;
	el.exportButton.disabled = !hasDoc || state.exporting || !state.exportFormats.length;
	el.printButton.disabled = !hasDoc || !state.ready || state.exporting || document.body.hasAttribute("data-busy");
}

function updateEditorTools() {
	el.viewerPanel.classList.toggle("editing", state.editing);
	el.app?.classList.toggle("is-editing", state.editing);
	el.editButton.disabled = !state.doc || !state.ready || state.exporting || document.body.hasAttribute("data-busy");
	el.editButton.setAttribute("data-pressed", String(state.editing));
	el.editButton.title = state.editing ? "阅读" : "编辑";
	el.saveButton.disabled = !state.doc || !state.ready || state.exporting || state.saving || (!state.editorInfo && !state.ofdBytes);
	el.saveAsButton.disabled = el.saveButton.disabled;
	el.editorTools.hidden = !state.editing;
	if (!state.editing) {
		tableController.cancelDrag();
		tableController.closeGridPopover();
		el.editNotice.hidden = true;
		el.searchReplacePanel.hidden = true;
		fontPicker.setDisabled(true);
		sizePicker.setDisabled(true);
		if (canvasEditor.enabled) canvasEditor.setEnabled(false);
		return;
	}
	el.editNotice.textContent = state.editorInfo?.editWarnings?.join(" · ") || "";
	el.editNotice.hidden = !el.editNotice.textContent;
	updateSearchReplaceControls();
	updateEditorPageButtons();
	const enabled = state.selectObjects && !state.panMode && !sealPreview && !resourceManager.pick;
	canvasEditor.setEnabled(enabled);
	el.undoButton.disabled = !state.editorInfo?.canUndo || !state.ready || state.exporting;
	el.redoButton.disabled = !state.editorInfo?.canRedo || !state.ready || state.exporting;
	updateObjectControls(canvasEditor.selected);
}

function updateObjectDistribution(item, disabled) {
	const tab = documentTab(), state = tab.state;
	const ids = item?.items?.slice().sort((a, b) => a.order - b.order).map(member => member.id) || [];
	if (disabled || ids.length < 3) state.objectDistribution = null;
	else {
		const { openSeq, wasmSeq } = state, revision = state.editorInfo?.revision;
		const key = JSON.stringify([openSeq, wasmSeq, revision, item.index, ids]);
		if (state.objectDistribution?.key !== key) {
			const request = state.objectDistribution = { key, axes: [] };
			const current = () => !tab.closed && state.objectDistribution === request && state.openSeq === openSeq && state.wasmSeq === wasmSeq && state.editorInfo?.revision === revision;
			callTabWASM(tab, "ofdgoDistributionAxes", item.index, ids).then(axes => {
				if (!current()) return;
				request.axes = axes;
				if (isForegroundDocument(tab)) updateObjectControls(canvasEditor.selected);
			}).catch(error => {
				if (current() && isForegroundDocument(tab)) showError(error, false);
			});
		}
	}
	const axes = state.objectDistribution?.axes || [];
	el.objectDistribute.disabled = disabled || !axes.length;
	for (const option of el.objectDistribute.options) if (option.value) option.disabled = !axes.includes(option.value);
}

let objectControlsFrame = 0;
let lastObjectControlsFingerprint = "";

function objectControlsFingerprint(item) {
	const editing = canvasEditor.input;
	const rich = editing?.rich;
	const hist = rich || editing?.history;
	const style = currentTextStyle();
	const align = rich ? richTextAlignment(rich.model, ...rich.selection()) : (style?.align || "");
	const selId = item ? (Array.isArray(item.id) ? item.id.join(",") : String(item.id ?? "")) : "";
	return [
		state.editing ? 1 : 0,
		state.ready ? 1 : 0,
		state.exporting ? 1 : 0,
		selId,
		item?.type || "",
		editing ? 1 : 0,
		editing?.composing ? 1 : 0,
		editing?.saving ? 1 : 0,
		editing?.reflow ? 1 : 0,
		hist ? `${hist.index}/${hist.entries.length}` : `${state.editorInfo?.canUndo ? 1 : 0}/${state.editorInfo?.canRedo ? 1 : 0}`,
		style?.font ?? "",
		style?.size ?? "",
		style?.color ?? "",
		style?.bold ?? "",
		style?.italic ?? "",
		style?.underline ?? "",
		style?.strikeout ?? "",
		style?.shadow ?? "",
		style?.background ?? "",
		style?.wrap ?? "",
		style?.paragraphHeight ?? "",
		style?.letterSpacing ?? "",
		align,
	].join("|");
}

function cancelScheduledObjectControlsUpdate() {
	if (objectControlsFrame) {
		cancelAnimationFrame(objectControlsFrame);
		objectControlsFrame = 0;
	}
	lastObjectControlsFingerprint = "";
}

function scheduleObjectControlsUpdate() {
	if (objectControlsFrame) return;
	objectControlsFrame = requestAnimationFrame(() => {
		objectControlsFrame = 0;
		const item = canvasEditor.selected;
		const fp = objectControlsFingerprint(item);
		if (fp === lastObjectControlsFingerprint) return;
		lastObjectControlsFingerprint = fp;
		updateObjectControls(item, false, fp);
	});
}

function updateObjectControls(item, reset = false, fingerprint = null) {
	if (fingerprint === null) lastObjectControlsFingerprint = "";
	if (item && (!item.type && !item.items && !item.draft || item === state.textDefaults)) item = canvasEditor.selected;
	const members = item?.items || (item ? [item] : []);
	const disabled = !item || Boolean(item.draft) || !state.ready || state.exporting;
	el.deleteObjectButton.disabled = disabled || !canEditObject(item, "delete");
	el.copyObjectButton.disabled = disabled || !canEditObject(item, "copy");
	el.objectStyleButton.disabled = disabled || !canEditObject(item, "transform") || members.some(member => member.type === "Signature");
	const cropping = Boolean(canvasEditor.crop);
	el.objectBoundsButton.disabled = disabled || cropping || !canEditObject(item, "transform");
	el.objectAlign.disabled = disabled || cropping || !canEditObject(item, "arrange");
	el.objectRotate.disabled = el.objectFlip.disabled = disabled || cropping || !canEditObject(item, members.some(member => member.scoped) ? "transform" : "arrange");
	el.cropImageButton.disabled = disabled || item.type !== "ImageObject" || !canEditObject(item, "cropImage");
	el.saveImageButton.disabled = disabled || !item.imageResource;
	el.imageFit.disabled = el.cropImageButton.disabled || cropping || Boolean(item.scoped && !canEditObject(item, "fitImage"));
	el.cropImageButton.textContent = cropping ? "完成" : "裁剪";
	el.cropImageButton.setAttribute("data-pressed", String(cropping));
	el.resetCropButton.textContent = cropping ? "取消" : "还原";
	el.resetCropButton.disabled = canEditObject(item, "resetCrop") ? disabled : el.cropImageButton.disabled || !cropping && (item.scoped ? !item.cropped : !item.imageBounds || ["x", "y", "width", "height"].every(key => Math.abs(item[key] - item.imageBounds[key]) < 1e-9));
	updateObjectDistribution(item, el.objectAlign.disabled);
	el.editObjectButton.disabled = disabled || (item.items ? !item.items.every(member => member.type === "TextObject" && !member.richText)
		: item.type === "TableObject" ? !canEditObject(item, "table")
		: !canEditObject(item, "children") && (item.type === "PathObject"
		|| !(item.type === "TextObject" && canEditObject(item, "rewriteText")) && !canEditObject(item, item.type === "TextObject" ? "textContent" : item.type === "ImageObject" ? "replaceImage" : "update")));
	el.editObjectButton.textContent = item?.type === "ImageObject" ? "替换" : "修改";
	el.multiSelectButton.disabled = !state.editing || !canvasEditor.enabled || !state.ready || state.exporting;
	const isTable = Boolean(item && !item.items && item.type === "TableObject" && item.table);
	const selection = isTable ? currentTextStyle() : selectedText(item);
	const text = isTable ? selection : selection ? currentTextStyle() : state.textDefaults;
	const tableStyle = isTable && text?.isTable && item === canvasEditor.selected && !canvasEditor.input ? text : null;
	const selectionEditing = Boolean(canvasEditor.input?.item.selectionIDs);
	const textDisabled = !state.editing || !state.ready || state.exporting || Boolean(item?.items && !selection) || Boolean(canvasEditor.input?.composing || canvasEditor.input?.saving);
	fontPicker.setDisabled(textDisabled || text !== state.textDefaults && !item.draft && !isTable && !canEditObject(item, "replaceFont"));
	sizePicker.setDisabled(textDisabled || text !== state.textDefaults && !item.draft && !isTable && (!canEditObject(item, "reflow") || Boolean(item?.items && !item.selectionIDs && !item.paragraphIDs) && !canEditObject(item, "layoutKnown")));
	el.textColorButton.disabled = el.textColor.disabled = textDisabled || text !== state.textDefaults && !item.draft && !item.richText && !isTable && !canEditObject(item, "paint");
	const formatsDisabled = textDisabled || selectionEditing || Boolean(item && !item.draft && !isTable && (!selection || !canEditObject(item, "textContent")));
	const mixedFormat = !formatsDisabled && Boolean(canvasEditor.input?.rich || item?.richText || selection?.items || isTable);
	for (const button of textFormatButtons) {
		button.disabled = formatsDisabled;
		const key = button.dataset.textFormat;
		button.setAttribute("data-pressed", !formatsDisabled && mixedFormat && text[key] === undefined ? "mixed" : String(!formatsDisabled && Boolean(text[key])));
	}
	textBackground.disabled = formatsDisabled;
	const bgMixed = Boolean(mixedFormat && text.background === undefined);
	textBackground.classList.toggle("mixed-color", bgMixed);
	textBackground.dataset.mixed = bgMixed ? "1" : "";
	if (reset || textBackground.disabled || document.activeElement !== textBackground) {
		textBackground.value = bgMixed ? "#010101" : text.background || textBackgroundChoice;
	}
	syncColorIndicator(textBackground);
	const richHistory = canvasEditor.input?.rich || canvasEditor.input?.history;
	if (richHistory) {
		el.undoButton.disabled = textDisabled || richHistory.index === 0;
		el.redoButton.disabled = textDisabled || richHistory.index === richHistory.entries.length - 1;
	} else {
		el.undoButton.disabled = !state.editorInfo?.canUndo || !state.ready || state.exporting;
		el.redoButton.disabled = !state.editorInfo?.canRedo || !state.ready || state.exporting;
	}
	const tableCellEditing = Boolean(canvasEditor.input?.item?.tableCell);
	el.textLineHeight.disabled = el.textSpacing.disabled = el.textSize.disabled || selectionEditing;
	el.textWrap.disabled = el.textLineHeight.disabled || text === state.textDefaults || isTable || tableCellEditing;
	const reflow = el.textReflow, positioned = canvasEditor.input?.source && (item?.selectionIDs || !canEditObject(item, "layoutKnown"));
	reflow.hidden = !positioned;
	el.textWrap.hidden = !!positioned;
	reflow.disabled = textDisabled || !canEditObject(item, "reflow") || !!canvasEditor.input?.reflow;
	el.paragraphButton.disabled = el.textLineHeight.disabled || isTable || tableCellEditing;
	const alignDisabled = el.textSize.disabled || selectionEditing || Boolean(item?.selectionIDs);
	const layoutKnown = text === state.textDefaults || Boolean(item?.draft) || isTable || canEditObject(item, "layoutKnown");
	const rich = canvasEditor.input?.rich;
	const alignment = isTable ? text.align ?? "" : item?.items && !item.paragraphIDs ? text.align ?? "" : rich ? richTextAlignment(rich.model, ...rich.selection()) : item?.richText ? richTextAlignment(item.richText) : layoutKnown ? text.align || "left" : "";
	for (const button of textAlignButtons) {
		button.disabled = alignDisabled;
		button.setAttribute("data-pressed", String(!alignDisabled && alignment === button.dataset.textAlign));
	}
	el.textLineHeight.placeholder = (rich || item?.richText || item?.items || isTable) && text.paragraphHeight === undefined ? "混合" : layoutKnown ? "自动" : "原文";
	el.textSpacing.placeholder = (rich || item?.richText || item?.items || isTable) && text.letterSpacing === undefined ? "混合" : layoutKnown ? "0" : "原文";
	el.textWrap.setAttribute("data-pressed", !el.textWrap.disabled && selection?.items && text.wrap === undefined ? "mixed" : String(!el.textWrap.disabled && Boolean(text.wrap)));
	if (reset || document.activeElement !== el.textLineHeight) {
		el.textLineHeight.value = text.paragraphHeight ? String(displayPoints(text.paragraphHeight)) : "";
	}
	if (reset || document.activeElement !== el.textSpacing) {
		el.textSpacing.value = text.letterSpacing ? String(displayPoints(text.letterSpacing)) : "";
	}
	updateTextFonts(item, false, false, tableStyle);
	sizePicker.setSize(text.size === undefined ? NaN : displayPoints(text.size), reset);
	const textColorMixed = !el.textColor.disabled && Boolean(selection && !text.color);
	el.textColor.classList.toggle("mixed-color", textColorMixed);
	el.textColor.dataset.mixed = textColorMixed ? "1" : "";
	el.textColorButton.title = selection && !text.color ? "字色不同" : "字色";
	if (reset || el.textColor.disabled || document.activeElement !== el.textColor) {
		el.textColor.value = textColorMixed ? "#010101" : text.color || textColorChoice;
	}
	syncColorIndicator(el.textColor);
	if (!tableController.syncToolbar(item, reset, tableStyle)) {
		const path = selectedPath(item);
		for (const [button, key, fallback] of [[el.shapeFill, "fill", shapeFillDefault], [el.shapeStroke, "stroke", shapeStrokeDefault]]) {
			if (path?.items && path[key] === undefined) setShapePaintState(button, "mixed");
			else if (path) setShapePaintState(button, String(Boolean(path[key])));
			else setShapePaintState(button, String(fallback));
		}
		for (const [input, key, choice] of [[el.shapeFillColor, "fillColor", shapeFillColorChoice], [el.shapeStrokeColor, "strokeColor", shapeStrokeColorChoice]]) {
			const mixed = Boolean(path?.items && path[key] === undefined);
			input.classList.toggle("mixed-color", mixed);
			input.dataset.mixed = mixed ? "1" : "";
			if (reset || input.disabled || document.activeElement !== input) {
				input.value = mixed ? "#010101" : path?.[key] || choice;
			}
			syncColorIndicator(input);
		}
		el.shapeWidth.placeholder = path?.items && path.lineWidth === undefined ? "混合" : "";
		if (path && canEditObject(path, "paint")) {
			if (reset || document.activeElement !== el.shapeWidth) {
				el.shapeWidth.value = path.lineWidth === undefined ? "" : displayPoints(path.lineWidth);
			}
		} else if (reset || document.activeElement !== el.shapeWidth) {
			el.shapeWidth.value = shapeWidthDefault;
		}
	}
	updateDrawingControls();
	const orders = members.map(member => member.position).sort((a, b) => a - b);
	const count = members[0]?.count || 0;
	const canRaise = orders.some((order, i) => order !== count - orders.length + i);
	const canLower = orders.some((order, i) => order !== i);
	el.objectOrder.disabled = disabled || cropping || count <= orders.length || !canEditObject(item, "order")
		|| members.some(member => member.container !== members[0].container);
	for (const option of el.objectOrder.options) {
		option.disabled = el.objectOrder.disabled || (["up", "top"].includes(option.value) ? !canRaise : !canLower);
	}
}

function updateAnnotationButton() {
	el.annotationButton.setAttribute("data-pressed", String(state.renderAnnotations));
}

function wasmCallOptions(options) {
	return { [WASM_CALL_OPTIONS]: true, ...options };
}

async function callWASM(name, ...args) {
	return callTabWASM(documentTab(), name, ...args);
}

async function callRenderPage(args, task) {
	return callTabWASM(documentTab(), "ofdgoRenderPage", ...args, wasmCallOptions({ task, signal: task?.controller?.signal }));
}

async function callPageText(pageIndex, options = {}) {
	return callTabWASM(options?.tab || documentTab(), "ofdgoPageText", pageIndex, wasmCallOptions({
		priority: typeof options?.priority === "number" ? options.priority : 6,
		signal: options?.signal,
		background: Boolean(options?.background),
		task: options?.task,
	}));
}

function operationRequest(tab) {
	return [...wasmRequests.values()].findLast(request => request.tab === tab && request.cancellable && !request.name.includes("Print"));
}

function operationProgress(request, progress) {
	const text = request.name.includes("Print") ? "正在准备打印" : request.name === "ofdgoEditDocument" ? "正在准备编辑" : request.name.includes("Save") ? "正在准备保存" : request.name.includes("Export") ? "正在准备导出" : "正在准备文档";
	const completed = progress?.phase === "convert" && progress.total > 0;
	const label = completed ? `${text} · ${progress.completed} / ${progress.total} 页` : text;
	request.progress = {text:label, percent:completed ? progress.completed / progress.total * 100 : null};
	if (request.name.includes("Print")) {
		if (request.tab.print?.context) request.tab.print.status(label, true);
	} else if (operationRequest(request.tab) === request) {
		request.tab.progress = request.progress;
		if (isForegroundDocument(request.tab)) setProgress(label, request.tab.progress.percent);
	}
}

function finishOperation(request) {
	if (request.tab.preparationBusy && !operationRequest(request.tab)) {
		request.tab.preparationBusy = false;
		if (!request.tab.closed) setBusy(false, "", 0, "", request.tab);
	}
	if (request.cancellable && isForegroundDocument(request.tab) && !operationRequest(request.tab)) {
		el.cancelExportButton.hidden = !request.tab.state.saving && !request.tab.state.exporting;
	}
}

function cancelDocumentPreparation(tab) {
	if (!tab.state.sourceFormat || tab.state.sourceComplete) return;
	for (const [id, request] of wasmRequests) if (request.tab === tab && (request.preparing || request.name === "ofdgoPrepareSave")) cancelOperation(id);
}

function cancelOperation(id) {
	const request = wasmRequests.get(id);
	if (!request) return;
	request.canceled = true;
	if (request.preparing) {
		wasmRequests.delete(id);
		request.reject(new DOMException("操作已取消", "AbortError"));
	} else request.tab.worker?.postMessage({type:"cancel", id});
}

async function prepareOperation(id, request) {
	request.preparing = true;
	request.cancellable = true;
	const tab = request.tab;
	if (!request.name.includes("Print")) {
		if (!tab.busy) tab.preparationBusy = true;
		setBusy(true, tab.progress?.text || "正在准备文档", null, "", tab);
		if (isForegroundDocument(tab)) {
			el.cancelExportButton.hidden = false;
			el.cancelExportButton.disabled = false;
		}
	}
	operationProgress(request);
	try {
		await completeSource(tab, true);
		if (wasmRequests.get(id) !== request || request.canceled || tab.closed) return;
		request.preparing = false;
		request.send();
	} catch (err) {
		if (wasmRequests.get(id) !== request) return;
		wasmRequests.delete(id);
		request.reject(err);
	}
}

async function callTabWASM(tab, name, ...args) {
	let callOptions = null;
	if (args.length > 0 && args.at(-1)?.[WASM_CALL_OPTIONS]) {
		callOptions = args.pop();
	}
	const renderTask = callOptions?.task || null;
	const signal = callOptions?.signal || null;
	const state = tab.state;
	const doc = state.doc, editor = state.editorInfo;
	const visible = isForegroundDocument(tab);
	if (signal?.aborted) throw new DOMException("操作已取消", "AbortError");
	if (tab.closed) throw new Error("文档已关闭");
	if (state.wasmExited) {
		if (workspace.active === tab) scheduleWASMRecovery();
		throw new Error(state.wasmRecovering ? STATUS.recovering : "引擎运行中断");
	}
	if (!state.ready) {
		throw new Error("引擎尚未就绪");
	}
	return new Promise((resolve, reject) => {
		const id = ++wasmRequestID;
		if (renderTask) renderTask.requestID = id;
		callOptions?.onId?.(id);
		const onAbort = signal ? () => cancelOperation(id) : null;
		const cleanupSignal = () => {
			if (signal && onAbort) signal.removeEventListener("abort", onAbort);
		};
		if (name === "ofdgoPrepareSave" || name === "ofdgoSaveSnapshot") {
			state.saveRequestID = id;
			if (visible) {
				el.cancelExportButton.hidden = false;
				el.cancelExportButton.disabled = false;
			}
		}
		if (name === "ofdgoResources" && workspace.active === tab && resourceElements.Panel.open) resourceManager.requestID = id;
		const request = {name, openSeq:state.openSeq, tab, id, cancellable:name === "ofdgoEditDocument" || name === "ofdgoProcessFonts",
			resolve:value => { cleanupSignal(); finishOperation(request); resolve(mergeEditorSummary(tab, value, doc, editor)); }, reject:err => { cleanupSignal(); finishOperation(request); reject(err); }};
		wasmRequests.set(id, request);
		if (signal && onAbort) signal.addEventListener("abort", onAbort, { once: true });
		if (request.cancellable && visible) { el.cancelExportButton.hidden = false; el.cancelExportButton.disabled = false; }
		if (name === "ofdgoExportMedia") wasmRequests.get(id).mediaID = args[0];
		if (nativeHost) {
			if (name === "ofdgoOpenSource") args.push([]);
		} else if (name === "ofdgoOpenSource" || state.sourceFormat && !state.editorInfo) {
			request.localFonts = fontManager.localEntries();
			if (name === "ofdgoOpenSource") args.push([...request.localFonts.keys()]);
		}
		if (name === "ofdgoImportDocuments" || name === "ofdgoImportImages" || name === "ofdgoExportImages" || name === "ofdgoOpenSource" || name === "ofdgoExportPage" || name === "ofdgoExportDocument" || name === "ofdgoExportAttachment" || name === "ofdgoExportResource" || name === "ofdgoExportVersion" || name === "ofdgoSaveDocument" || name === "ofdgoSaveSigned" || name === "ofdgoImportPages") {
			state.exportRequestID = id;
			if (visible) {
				el.cancelExportButton.hidden = false;
				el.cancelExportButton.disabled = false;
			}
		}
		try {
			const transfer = callOptions?.transfer ? [...callOptions.transfer] : [];
			if ((name === "ofdgoOpen" || name === "ofdgoOpenSource" || name === "ofdgoLoadImport") && !nativeHost && ArrayBuffer.isView(args[0])) {
				args[0] = new Blob([args[0]]);
			}
			const message = {id, name, args};
			if (name === "ofdgoLoadSource") {
				message.background = true;
				message.priority = 9;
				message.preload = true;
			}
			if (name === "ofdgoRenderPage") {
				const priority = typeof args[7] === "number" ? args[7] : (args[6] ? 5 : 2);
				message.priority = priority;
				if (priority >= 6) message.preload = true;
			}
			if (typeof callOptions?.priority === "number") message.priority = callOptions.priority;
			if (callOptions?.background !== undefined) message.background = Boolean(callOptions.background);
			if (callOptions?.preload !== undefined) message.preload = Boolean(callOptions.preload);
			request.send = () => tab.worker.postMessage(message, transfer);
			request.send();
		} catch (err) {
			cleanupSignal();
			wasmRequests.delete(id);
			request.reject(err);
		}
	});
}

async function mergeEditorSummary(tab, value, document, editor) {
	if (value && typeof value === "object") {
		if (value.defaultPageSize && value.pageCount) normalizeDocument(value);
		if (value.doc && typeof value.doc === "object" && value.doc.defaultPageSize && value.doc.pageCount) normalizeDocument(value.doc);
	}
	if (!value?.incremental) return value;
	if ((value.baseRevision || 0) !== editor?.revision) return {...value, ...await callTabWASM(tab, "ofdgoEditorInfo"), incremental:false, detailsUnchanged:false, resynchronized:true, changes:{all:true}};
	const capabilities = editor.pageCapabilities.slice();
	const oldSparse = sparsePagesMeta.get(document?.pages);
	let pages;
	let result;
	if (oldSparse) {
		const overrides = new Map(oldSparse.overrides);
		const idToIndex = new Map(oldSparse.idToIndex);
		for (const [position, page] of value.pages.entries()) {
			const idx = page.index;
			const previous = overrides.get(idx);
			const oldID = previous?.id ?? oldSparse.defaultPageID(idx);
			const oldKey = referenceIDKey(oldID);
			if (idToIndex.get(oldKey) === idx) idToIndex.delete(oldKey);
			overrides.set(idx, page);
			if (page.id !== undefined) idToIndex.set(referenceIDKey(page.id), idx);
			capabilities[idx] = value.pageCapabilities[position];
		}
		pages = createSparsePages(oldSparse.count, oldSparse.baseWidth, oldSparse.baseHeight, oldSparse.pageIds, oldSparse.pageIdRange, overrides, idToIndex);
		result = {
			...value,
			pages,
			defaultPageSize: document.defaultPageSize,
			pageOverrides: [...overrides.values()],
			pageIds: document.pageIds,
			pageIdRange: document.pageIdRange,
			pageCapabilities: capabilities,
		};
	} else {
		pages = document.pages.slice();
		for (const [position, page] of value.pages.entries()) {
			pages[page.index] = page;
			capabilities[page.index] = value.pageCapabilities[position];
		}
		result = {...value, pages, pageCapabilities:capabilities};
	}
	if (value.detailsUnchanged && !document.detailsPending && !document.detailsError) {
		for (const key of ["structures", "structureError", "fontCount", "signatureCount", "ofdSignatureProtected", "signatureError", "attachmentError", "attachments", "fonts", "signatures", "detailsPending", "detailsError"]) result[key] = document[key];
	}
	return result;
}

function showError(err, empty = !state.doc) {
	const message = String(err.message || err);
	setStatus(message);
	if (empty) {
		setEmpty(message);
	}
}

function setBusy(busy, text = "", percent = 0, status = "", tab = documentTab()) {
	const operation = operationRequest(tab);
	if (!busy && operation) tab.preparationBusy = true;
	busy ||= Boolean(tab.editTask || tab.editSwitching || tab.importLoadingSeq || tab.loadingSeq && tab.loadingSeq === tab.state.openSeq || operation);
	if (operation?.preparing && operation.progress) ({text, percent} = operation.progress);
	const resumeSearch = tab.busy && !busy && tab.state.searchPaused;
	tab.busy = busy;
	if (text) tab.progress = {text, percent};
	if (status) tab.status = status;
	if (!isForegroundDocument(tab)) return;
	document.body.toggleAttribute("data-busy", busy);
	el.newButton.disabled = false;
	el.documentNewTab.disabled = workspace.closing;
	el.pageLayoutButton.disabled = busy || !(state.doc?.pageCount > 1);
	el.closeButton.disabled = !(state.doc || tab.opening || tab.error) || workspace.closing;
	el.refreshAppButton.disabled = busy;
	updateStructureControls();
	updateDocumentFontControls();
	updateDocumentControls();
	renderSecurity();
	updateDisplayControls();
	el.editButton.disabled = busy || Boolean(sealPreview || resourceManager.pick) || !state.doc || !state.ready || state.exporting;
	el.closePanel.inert = busy && !el.closePanel.open;
	el.createForm.inert = busy && !state.imageImporting;
	updateCreateOptions();
	el.insertForm.inert = busy;
	el.pageForm.inert = busy;
	el.paragraphForm.inert = busy;
	el.infoForm.inert = busy;
	el.documentForm.inert = busy;
	el.versionForm.inert = busy;
	el.attachmentForm.inert = busy;
	el.annotationForm.inert = busy;
	annotationFields.CreateForm.inert = busy;
	el.importForm.inert = busy && !state.importing;
	for (const input of [el.importFile, el.importRange, el.importPosition, el.importOutlines]) input.disabled = busy;
	updateImportControls(busy);
	el.batchPagesForm.inert = busy;
	el.objectStyleForm.inert = busy || Boolean(tab.exportingSelection);
	el.objectBoundsForm.inert = busy;
	el.outlineForm.inert = busy;
	el.structureForm.inert = busy;
	el.redactForm.inert = busy;
	el.stampLibraryForm.inert = busy;
	el.outlineList.inert = busy;
	el.navigationTabs.inert = busy && !(tab.preparationBusy && operation?.preparing && operation.name === "ofdgoAnnotationInfos");
	el.pageSelectionTools.inert = busy;
	el.pageList.inert = busy;
	el.annotationsPanel.inert = busy;
	el.searchPanel.inert = busy;
	el.editorTools.inert = busy || Boolean(sealPreview || resourceManager.pick);
	el.structureList.inert = busy;
	el.signatureList.inert = busy;
	el.fontList.inert = busy;
	el.docFontList.inert = busy;
	if (!busy) {
		if (resumeSearch) queueMicrotask(() => {
			if (isForegroundDocument(tab) && !tab.busy && !tab.refreshPending && tab.state.searchPaused) searchDocument();
		});
		el.progressPanel.hidden = !state.saving;
		if (state.saving) {
			el.cancelExportButton.hidden = false;
			setProgress("正在保存文档", null);
		}
		flushPendingFontTasks(tab);
		if (!state.editing && !state.exporting && state.openActionEnabled && !state.openActionTask
			&& (state.openActionPending?.sequence === state.openSeq || state.openActionDocument
				|| state.doc?.pages[state.pageIndex]?.id && state.doc.pages[state.pageIndex].id !== state.openActionPage && pageView.pageHasOpenAction(state.pageIndex))) scheduleOpenActions();
		return;
	}
	el.exportPanel.close();
	pageView.endPan();
	el.progressPanel.hidden = !text;
	setProgress(text, percent, status);
	if (operationRequest(tab)) { el.cancelExportButton.hidden = false; el.cancelExportButton.disabled = false; }
}

function setProgress(text = "", percent = 0, status = "", tab = documentTab()) {
	tab.progress = {text, percent};
	if (status) tab.status = status;
	if (!isForegroundDocument(tab)) return;
	if (text) {
		el.progressLabel.textContent = text;
	}
	if (status) {
		setStatus(status);
	}
	el.progressBar.parentElement.hidden = percent === null;
	if (percent === null) {
		return;
	}
	const value = Math.max(0, Math.min(100, percent));
	el.progressBar.style.width = `${value}%`;
}

function setStatus(text) {
	documentTab().status = text;
	el.statusText.textContent = text;
}

function setEmpty(text) {
	el.emptyState.hidden = false;
	el.pageFrame.hidden = true;
	el.emptyState.textContent = text;
}

function formatSize(value) {
	if (!Number.isFinite(value) || value <= 0) {
		return "-";
	}
	return value.toFixed(1).replace(/\.0$/, "");
}

function downloadBytes(bytes, mime, name) {
	if (nativeHost) return nativeHost.download(bytes, mime, name).catch(error => { if (error.name !== "AbortError") showError(error, false); });
	const blob = new Blob([bytes], { type: mime });
	const link = document.createElement("a");
	const url = URL.createObjectURL(blob);
	link.href = url;
	link.download = name;
	document.body.append(link);
	link.click();
	link.remove();
	window.setTimeout(() => URL.revokeObjectURL(url), 30000);
}

function baseFileName() {
	const base = (state.fileName || state.doc?.title || "ofdgo").replace(/\.[^.]+$/, "");
	return base.replace(/[\\/:*?"<>|]+/g, "_").trim() || "ofdgo";
}

function pageFileName(extension) {
	const page = String(state.pageIndex + 1).padStart(String(state.doc?.pageCount || 1).length, "0");
	return `${baseFileName()}_${page}.${extension}`;
}

function exportFormatInfo(value) {
	return state.exportFormats.find((format) => format.value === value) || null;
}

function resolveSaveDocumentFormat(file, formats) {
	const name = String(file?.name || "").trim().toLowerCase();
	const matched = formats.find((item) => name.endsWith(`.${item.extension}`));
	if (matched) return matched;
	const index = file?.filterIndex;
	if (Number.isInteger(index) && index >= 0 && index < formats.length) return formats[index];
	return formats[0];
}

function exportFormatUsesDPI(value) {
	return value === "png" || value === "jpg";
}

function updateCompressionControl() {
	const label = el.outputCompression.selectedOptions[0]?.textContent || "";
	el.compressionValue.textContent = label;
	el.compressionValue.dataset.short = ["原", "无", "轻", "均", "强"][Number(el.outputCompression.value)] || "";
	el.outputCompression.title = label ? `压缩模式：${label}` : "压缩模式";
}

function updateExportControls() {
	el.exportDPI.disabled = !exportFormatUsesDPI(el.exportFormat.value);
}

function updateDPIControl() {
	el.imageDPI.disabled = !state.ready || !state.doc || state.editing || state.exporting || document.body.hasAttribute("data-busy") || pageView.displayMode() !== "raster";
	el.imageDPI.title = `位图精度：${currentImageDPI()} DPI`;
	el.dpiValue.textContent = String(currentImageDPI());
	updateExportControls();
	updateCompressionControl();
}

function currentImageDPI() {
	return Number.parseFloat(el.imageDPI.value) || DEFAULT_IMAGE_DPI;
}

function currentExportDPI() {
	return Number.parseFloat(el.exportDPI.value) || DEFAULT_IMAGE_DPI;
}

function formatBytes(size) {
	if (!Number.isFinite(size) || size <= 0) {
		return "0 KB";
	}
	if (size < 1024 * 1024) {
		return `${Math.round(size / 1024)} KB`;
	}
	return `${(size / 1024 / 1024).toFixed(1)} MB`;
}

function nextFrame() {
	return new Promise((resolve) => requestAnimationFrame(resolve));
}

function waitForPaint() {
	return new Promise((resolve) => requestAnimationFrame(() => requestAnimationFrame(resolve)));
}

let cachedSealFontKey = "", cachedSealFontBytes = null;

async function resolveAvailableFontBytes(tab = documentTab()) {
	try {
		if (tab && !tab.state.textFontInitialized && tab.state.ready) {
			await initializeTextFont(tab);
		}
		if (tab && !isForegroundDocument(tab)) return null;
		const choice = textFontChoice() || fontManager.editorFonts().find(f => !f.disabled);
		if (!choice || choice.disabled) {
			cachedSealFontKey = "";
			cachedSealFontBytes = null;
			return null;
		}
		const key = `${tab?.id || ""}:${tab?.state?.wasmSeq ?? 0}:${choice.source || ""}:${choice.id || choice.key || choice.name || ""}`;
		if (key === cachedSealFontKey && cachedSealFontBytes) return cachedSealFontBytes;
		const bytes = await readTextFont(choice, tab);
		cachedSealFontKey = key;
		cachedSealFontBytes = bytes;
		return bytes;
	} catch {}
	return null;
}

function createStampDraft() {
	return {
		activeTab: "generator",
		sealBytes: null,
		sealURL: "",
		sealSize: { w: 42, h: 42 },
		sealPreviewSeq: 0,
		signatureHasInk: false,
		signatureProcessedBytes: null,
		signatureProcessedSize: null,
		signaturePhotoSeq: 0,
		padSnapshot: null,
		submitting: false,
	};
}

function tabStampDraft(tab = documentTab()) {
	return tab.stamp ||= createStampDraft();
}

function releaseStampDraft(tab) {
	const draft = tab?.stamp;
	if (!draft) return;
	if (draft.sealURL) {
		URL.revokeObjectURL(draft.sealURL);
		draft.sealURL = "";
	}
	draft.sealBytes = null;
	draft.signatureProcessedBytes = null;
	draft.signatureProcessedSize = null;
	draft.padSnapshot = null;
	draft.signatureHasInk = false;
	draft.submitting = false;
	draft.sealPreviewSeq++;
	draft.signaturePhotoSeq++;
}

function clearStampLibraryView() {
	const pad = el.signaturePad;
	if (pad.width > 0 && pad.height > 0) pad.getContext("2d").clearRect(0, 0, pad.width, pad.height);
	el.sealPreviewImage.hidden = true;
	el.sealPreviewImage.removeAttribute("src");
	el.sealPreviewPlaceholder.hidden = false;
}

function suspendStampLibrary(tab = documentTab()) {
	clearTimeout(sealPreviewTimer);
	sealPreviewTimer = 0;
	endSignatureStroke();
	const draft = tabStampDraft(tab);
	if (el.stampLibraryPanel.open && draft.signatureHasInk && !draft.signatureProcessedBytes && !draft.padSnapshot && el.signaturePad.width > 0 && el.signaturePad.height > 0) {
		const snapshot = document.createElement("canvas");
		snapshot.width = el.signaturePad.width;
		snapshot.height = el.signaturePad.height;
		snapshot.getContext("2d").drawImage(el.signaturePad, 0, 0);
		draft.padSnapshot = snapshot;
	} else if (!draft.signatureHasInk || draft.signatureProcessedBytes) {
		draft.padSnapshot = null;
	}
}

function restoreStampLibrary(tab = documentTab()) {
	const draft = tabStampDraft(tab);
	if (!el.stampLibraryPanel.open) {
		clearStampLibraryView();
		return;
	}
	if (draft.sealURL && draft.sealBytes) {
		el.sealPreviewImage.src = draft.sealURL;
		el.sealPreviewImage.hidden = false;
		el.sealPreviewPlaceholder.hidden = true;
	} else {
		el.sealPreviewImage.hidden = true;
		el.sealPreviewImage.removeAttribute("src");
		el.sealPreviewPlaceholder.hidden = false;
	}
	syncSealFieldState();
	syncStampActionState();
	if (draft.activeTab === "signature") {
		requestAnimationFrame(() => {
			if (!isForegroundDocument(tab) || !el.stampLibraryPanel.open) return;
			syncSignaturePadSize();
			if (draft.padSnapshot) {
				const pad = el.signaturePad, ctx = pad.getContext("2d");
				ctx.clearRect(0, 0, pad.width, pad.height);
				const ratio = Math.min(pad.width / draft.padSnapshot.width, pad.height / draft.padSnapshot.height);
				const dw = draft.padSnapshot.width * ratio, dh = draft.padSnapshot.height * ratio;
				ctx.drawImage(draft.padSnapshot, (pad.width - dw) / 2, (pad.height - dh) / 2, dw, dh);
				draft.padSnapshot = null;
			} else if (draft.signatureProcessedBytes?.length) {
				drawSignaturePhotoPreview(tab, draft.signatureProcessedBytes, ++draft.signaturePhotoSeq, false);
			}
			syncStampActionState();
		});
	}
}

let signaturePointerId = null;
let signatureLastPoint = null;
let signatureMidPoint = null;

function sealMinWidthMM(style) {
	if (style === "business") return 19;
	if (style === "oval") return 12;
	return 8;
}

function syncSealFieldState() {
	const style = el.sealStyle.value;
	const square = style === "square";
	const minW = sealMinWidthMM(style);
	el.sealWidthMM.min = String(minW);
	if (el.sealWidthMM.value && Number(el.sealWidthMM.value) < minW) {
		el.sealWidthMM.value = String(minW);
	}
	el.sealSubTitle.disabled = square;
	el.sealCode.disabled = square;
	el.sealNormal.disabled = !square;
	el.sealInverted.disabled = !square;
}

function syncSignaturePadSize() {
	const draft = tabStampDraft();
	const pad = el.signaturePad;
	const rect = pad.getBoundingClientRect();
	if (!rect.width || !rect.height) return;
	const dpr = Math.min(2, window.devicePixelRatio || 1);
	const targetW = Math.max(160, Math.round(rect.width * dpr));
	const targetH = Math.max(80, Math.round(rect.height * dpr));
	if (pad.width === targetW && pad.height === targetH) return;
	let snapshot = null;
	if (draft.signatureHasInk && !draft.signatureProcessedBytes && pad.width > 0 && pad.height > 0) {
		snapshot = document.createElement("canvas");
		snapshot.width = pad.width;
		snapshot.height = pad.height;
		snapshot.getContext("2d").drawImage(pad, 0, 0);
	}
	pad.width = targetW;
	pad.height = targetH;
	if (snapshot) {
		const ctx = pad.getContext("2d");
		const ratio = Math.min(targetW / snapshot.width, targetH / snapshot.height);
		const dw = snapshot.width * ratio, dh = snapshot.height * ratio;
		ctx.drawImage(snapshot, (targetW - dw) / 2, (targetH - dh) / 2, dw, dh);
	} else if (draft.signatureProcessedBytes?.length) {
		drawSignaturePhotoPreview(documentTab(), draft.signatureProcessedBytes, ++draft.signaturePhotoSeq, false);
	}
}

function syncStampActionState() {
	const draft = tabStampDraft();
	const canEdit = Boolean(state.doc && state.editing && !draft.submitting);
	el.sealDownloadButton.disabled = !draft.sealBytes;
	el.signatureClearButton.disabled = !draft.signatureHasInk;
	el.signatureDownloadButton.disabled = !draft.signatureHasInk;
	if (draft.activeTab === "generator") {
		el.stampInsertButton.disabled = !canEdit || !draft.sealBytes;
	} else {
		el.stampInsertButton.disabled = !canEdit || !draft.signatureHasInk;
	}
}

function switchStampTab(name) {
	const draft = tabStampDraft();
	draft.activeTab = name === "signature" ? "signature" : "generator";
	for (const [tab, view, key] of [
		[el.stampTabGenerator, el.stampGeneratorView, "generator"],
		[el.stampTabSignature, el.stampSignatureView, "signature"],
	]) {
		const active = key === draft.activeTab;
		tab.dataset.selected = String(active);
		view.hidden = !active;
	}
	for (const field of el.stampGeneratorView.querySelectorAll("input, select, textarea")) {
		field.disabled = draft.activeTab !== "generator";
	}
	el.stampGeneratorActions.hidden = draft.activeTab !== "generator";
	el.stampSignatureActions.hidden = draft.activeTab !== "signature";
	el.stampLibraryStatus.textContent = "";
	if (draft.activeTab === "generator") {
		syncSealFieldState();
		if (state.ready) renderVisualSealPreview();
	} else {
		requestAnimationFrame(() => syncSignaturePadSize());
	}
	syncStampActionState();
}

function openStampLibraryPanel() {
	if (!state.doc || !state.editing || !state.ready || isDocumentBusy()) return;
	el.stampLibraryStatus.textContent = "";
	el.stampLibraryPanel.showModal();
	switchStampTab("generator");
}

let sealPreviewTimer = 0;

function scheduleVisualSealPreview() {
	clearTimeout(sealPreviewTimer);
	if (!state.ready || !el.stampLibraryPanel.open) return;
	sealPreviewTimer = setTimeout(() => {
		sealPreviewTimer = 0;
		renderVisualSealPreview();
	}, 120);
}

async function renderVisualSealPreview() {
	clearTimeout(sealPreviewTimer);
	sealPreviewTimer = 0;
	const owner = documentTab();
	const draft = tabStampDraft(owner);
	const seq = ++draft.sealPreviewSeq;
	try {
		const fontData = await resolveAvailableFontBytes(owner);
		if (seq !== draft.sealPreviewSeq || !isForegroundDocument(owner) || !el.stampLibraryPanel.open) return;
		const style = el.sealStyle.value;
		const minW = sealMinWidthMM(style);
		const widthMM = Math.max(minW, Math.min(120, Number(el.sealWidthMM.value) || 42));
		const heightMM = style === "oval" ? Math.max(8, widthMM * 0.67) : style === "business" ? Math.max(8, widthMM * 0.43) : widthMM;
		const title = el.sealTitle.value.trim();
		const subTitle = el.sealSubTitle.value.trim();
		const code = el.sealCode.value.trim();
		const options = JSON.stringify({
			style,
			title,
			subTitle,
			code,
			color: el.sealColor.value || "#d61d24",
			widthMM,
			heightMM,
			dpi: 300,
			inverted: el.sealInverted.checked,
		});
		const res = await callTabWASM(owner, "ofdgoGenerateVisualSeal", options, fontData);
		if (seq !== draft.sealPreviewSeq || !isForegroundDocument(owner) || !el.stampLibraryPanel.open) return;
		const bytes = res?.bytes instanceof Uint8Array ? res.bytes : new Uint8Array(res?.bytes || []);
		if (!bytes.length) throw new Error("印章生成为空");
		draft.sealBytes = bytes;
		draft.sealSize = { w: widthMM, h: heightMM };
		if (draft.sealURL) URL.revokeObjectURL(draft.sealURL);
		draft.sealURL = URL.createObjectURL(new Blob([bytes], { type: "image/png" }));
		el.sealPreviewImage.src = draft.sealURL;
		el.sealPreviewImage.hidden = false;
		el.sealPreviewPlaceholder.hidden = true;
		el.stampLibraryStatus.textContent = "";
		syncStampActionState();
	} catch (err) {
		if (seq !== draft.sealPreviewSeq || !isForegroundDocument(owner)) return;
		draft.sealBytes = null;
		if (draft.sealURL) {
			URL.revokeObjectURL(draft.sealURL);
			draft.sealURL = "";
		}
		el.sealPreviewImage.hidden = true;
		el.sealPreviewImage.removeAttribute("src");
		el.sealPreviewPlaceholder.hidden = false;
		el.stampLibraryStatus.textContent = err.message;
		syncStampActionState();
	}
}

async function insertStampBytesToPage(owner, bytes, widthMM = 42, heightMM = widthMM, label = "印章") {
	if (!isForegroundDocument(owner) || !owner.state.doc || !owner.state.editing || !bytes?.length || isDocumentBusy(owner)) return;
	const targetState = owner.state;
	const pageIndex = targetState.pageIndex || 0;
	const page = targetState.doc.pages?.[pageIndex] || { width: 210, height: 297 };
	let w = Math.max(4, widthMM);
	let h = Math.max(4, heightMM);
	const scale = Math.min(1, (page.width * 0.6) / w, (page.height * 0.6) / h);
	w *= scale;
	h *= scale;
	const x = Math.max(5, page.width - w - 20);
	const y = Math.max(5, page.height - h - 25);
	const payload = JSON.stringify({
		kind: "stamp",
		x,
		y,
		width: w,
		height: h,
		angle: 0,
		alpha: 255,
		creator: targetState.doc?.author || "",
		pages: String(pageIndex + 1),
	});
	const ok = await changeDocument("ofdgoWriteAnnotation", null, pageIndex, payload, null, bytes);
	if (ok) {
		documentDialogs.closeFor(owner, el.stampLibraryPanel);
		if (!isForegroundDocument(owner)) releaseStampDraft(owner);
		else {
			setStatus(`已插入${label}`);
			if (!canvasEditor.input && !formDialogOpen()) canvasEditor.focus();
		}
	}
}

function clearSignaturePad(tab = documentTab()) {
	const draft = tabStampDraft(tab);
	draft.signaturePhotoSeq++;
	if (isForegroundDocument(tab)) {
		const ctx = el.signaturePad.getContext("2d");
		ctx.clearRect(0, 0, el.signaturePad.width, el.signaturePad.height);
	}
	draft.signatureHasInk = false;
	draft.signatureProcessedBytes = null;
	draft.signatureProcessedSize = null;
	draft.padSnapshot = null;
	if (isForegroundDocument(tab)) syncStampActionState();
}

function drawSignaturePhotoPreview(owner, bytes, seq, updateState = true) {
	const draft = tabStampDraft(owner);
	const url = URL.createObjectURL(new Blob([bytes], { type: "image/png" }));
	const img = new Image();
	img.onload = () => {
		URL.revokeObjectURL(url);
		if (seq !== draft.signaturePhotoSeq || !isForegroundDocument(owner) || !el.stampLibraryPanel.open) return;
		syncSignaturePadSize();
		const ctx = el.signaturePad.getContext("2d");
		ctx.clearRect(0, 0, el.signaturePad.width, el.signaturePad.height);
		const ratio = Math.min(el.signaturePad.width / img.width, el.signaturePad.height / img.height);
		const dw = img.width * ratio, dh = img.height * ratio;
		ctx.drawImage(img, (el.signaturePad.width - dw) / 2, (el.signaturePad.height - dh) / 2, dw, dh);
		if (updateState) {
			draft.signatureProcessedBytes = bytes;
			draft.signatureProcessedSize = { w: img.naturalWidth || img.width, h: img.naturalHeight || img.height };
			draft.signatureHasInk = true;
			syncStampActionState();
		}
	};
	img.onerror = () => {
		URL.revokeObjectURL(url);
		if (seq !== draft.signaturePhotoSeq || !isForegroundDocument(owner)) return;
		if (updateState) {
			el.stampLibraryStatus.textContent = "图片预览加载失败";
			syncStampActionState();
		}
	};
	img.src = url;
}

function signatureDimensionsMM(pxW, pxH) {
	const ratio = pxW > 0 && pxH > 0 ? pxH / pxW : 0.35;
	let w = 38;
	let h = w * ratio;
	if (h > 44) {
		h = 44;
		w = h / ratio;
	} else if (h < 8) {
		h = 8;
		w = Math.min(80, h / ratio);
	}
	return { w, h };
}

async function exportSignaturePad() {
	const draft = tabStampDraft();
	if (draft.signatureProcessedBytes?.length) {
		const size = signatureDimensionsMM(draft.signatureProcessedSize?.w || 380, draft.signatureProcessedSize?.h || 140);
		return { bytes: draft.signatureProcessedBytes, widthMM: size.w, heightMM: size.h };
	}
	if (!draft.signatureHasInk) throw new Error("请先签名");
	const pad = el.signaturePad;
	const ctx = pad.getContext("2d");
	const imgData = ctx.getImageData(0, 0, pad.width, pad.height);
	const data = imgData.data;
	let minX = pad.width, minY = pad.height, maxX = -1, maxY = -1;
	for (let y = 0; y < pad.height; y++) {
		for (let x = 0; x < pad.width; x++) {
			if (data[(y * pad.width + x) * 4 + 3] > 0) {
				if (x < minX) minX = x;
				if (x > maxX) maxX = x;
				if (y < minY) minY = y;
				if (y > maxY) maxY = y;
			}
		}
	}
	if (maxX < minX || maxY < minY) throw new Error("请先签名");
	const margin = 6;
	const sx = Math.max(0, minX - margin);
	const sy = Math.max(0, minY - margin);
	const sw = Math.min(pad.width - sx, maxX - minX + 1 + margin * 2);
	const sh = Math.min(pad.height - sy, maxY - minY + 1 + margin * 2);
	const outCanvas = document.createElement("canvas");
	outCanvas.width = sw;
	outCanvas.height = sh;
	outCanvas.getContext("2d").drawImage(pad, sx, sy, sw, sh, 0, 0, sw, sh);
	const blob = await new Promise(resolve => outCanvas.toBlob(resolve, "image/png"));
	if (!blob) throw new Error("签名导出失败");
	const size = signatureDimensionsMM(sw, sh);
	return { bytes: new Uint8Array(await blob.arrayBuffer()), widthMM: size.w, heightMM: size.h };
}

function signaturePadPoint(event) {
	const rect = el.signaturePad.getBoundingClientRect();
	const scaleX = rect.width > 0 ? el.signaturePad.width / rect.width : 1;
	const scaleY = rect.height > 0 ? el.signaturePad.height / rect.height : 1;
	return {
		x: (event.clientX - rect.left) * scaleX,
		y: (event.clientY - rect.top) * scaleY,
		s: (scaleX + scaleY) / 2,
		p: event.pressure && event.pressure > 0 ? event.pressure : 0.5,
	};
}

function drawSignatureSamples(samples) {
	if (!signatureLastPoint) return;
	const ctx = el.signaturePad.getContext("2d");
	ctx.strokeStyle = el.signatureColor.value || "#111827";
	ctx.lineCap = "round";
	ctx.lineJoin = "round";
	for (const sample of samples) {
		const raw = signaturePadPoint(sample);
		if (Math.hypot(raw.x - signatureLastPoint.x, raw.y - signatureLastPoint.y) < 0.5) continue;
		const p = signatureLastPoint.p + (raw.p - signatureLastPoint.p) * 0.4;
		const pt = { ...raw, p };
		const mid = { x: (signatureLastPoint.x + pt.x) / 2, y: (signatureLastPoint.y + pt.y) / 2 };
		const from = signatureMidPoint || signatureLastPoint;
		const base = (Number(el.signatureWidth.value) || 3) * pt.s;
		ctx.lineWidth = Math.max(1, base * (0.65 + pt.p * 0.9));
		ctx.beginPath();
		ctx.moveTo(from.x, from.y);
		ctx.quadraticCurveTo(signatureLastPoint.x, signatureLastPoint.y, mid.x, mid.y);
		ctx.stroke();
		signatureLastPoint = pt;
		signatureMidPoint = mid;
	}
}

function endSignatureStroke(event = null) {
	if (signaturePointerId === null) return;
	if (event && event.pointerId !== signaturePointerId) return;
	if (event?.type === "pointerup" && signatureLastPoint && signatureMidPoint) {
		const ctx = el.signaturePad.getContext("2d");
		ctx.strokeStyle = el.signatureColor.value || "#111827";
		ctx.lineCap = "round";
		ctx.lineJoin = "round";
		const base = (Number(el.signatureWidth.value) || 3) * signatureLastPoint.s;
		ctx.lineWidth = Math.max(1, base * (0.65 + signatureLastPoint.p * 0.9));
		ctx.beginPath();
		ctx.moveTo(signatureMidPoint.x, signatureMidPoint.y);
		ctx.lineTo(signatureLastPoint.x, signatureLastPoint.y);
		ctx.stroke();
	}
	const pointerId = signaturePointerId;
	signaturePointerId = null;
	signatureLastPoint = null;
	signatureMidPoint = null;
	if (el.signaturePad.hasPointerCapture?.(pointerId)) {
		try { el.signaturePad.releasePointerCapture(pointerId); } catch {}
	}
}

el.signaturePad.addEventListener("pointerdown", event => {
	if (event.button !== 0 || signaturePointerId !== null) return;
	event.preventDefault();
	syncSignaturePadSize();
	const draft = tabStampDraft();
	signaturePointerId = event.pointerId;
	try { el.signaturePad.setPointerCapture(event.pointerId); } catch {}
	draft.signaturePhotoSeq++;
	draft.signatureProcessedBytes = null;
	draft.signatureProcessedSize = null;
	draft.padSnapshot = null;
	const pt = signaturePadPoint(event);
	signatureLastPoint = pt;
	signatureMidPoint = pt;
	const ctx = el.signaturePad.getContext("2d");
	const base = (Number(el.signatureWidth.value) || 3) * pt.s;
	const r = Math.max(0.5, base * (0.65 + pt.p * 0.9) / 2);
	ctx.fillStyle = el.signatureColor.value || "#111827";
	ctx.beginPath();
	ctx.arc(pt.x, pt.y, r, 0, Math.PI * 2);
	ctx.fill();
	if (!draft.signatureHasInk) {
		draft.signatureHasInk = true;
		syncStampActionState();
	}
});
el.signaturePad.addEventListener("pointermove", event => {
	if (signaturePointerId === null || event.pointerId !== signaturePointerId || !signatureLastPoint) return;
	const coalesced = event.getCoalescedEvents?.();
	drawSignatureSamples(coalesced?.length ? coalesced : [event]);
});
el.signaturePad.addEventListener("pointerup", endSignatureStroke);
el.signaturePad.addEventListener("pointercancel", endSignatureStroke);
el.signaturePad.addEventListener("lostpointercapture", endSignatureStroke);

el.stampLibraryClose.addEventListener("click", () => { if (!el.stampLibraryForm.inert && !tabStampDraft().submitting) el.stampLibraryPanel.close(); });
el.stampLibraryPanel.addEventListener("cancel", event => { if (el.stampLibraryForm.inert || tabStampDraft().submitting) event.preventDefault(); });
el.stampLibraryPanel.addEventListener("close", () => {
	clearTimeout(sealPreviewTimer);
	sealPreviewTimer = 0;
	endSignatureStroke();
	const tab = documentTab();
	releaseStampDraft(tab);
	clearStampLibraryView();
	el.signaturePhotoFile.value = "";
	el.stampLibraryStatus.textContent = "";
	syncStampActionState();
});
el.stampTabGenerator.addEventListener("click", () => switchStampTab("generator"));
el.stampTabSignature.addEventListener("click", () => switchStampTab("signature"));
el.sealStyle.addEventListener("change", () => {
	syncSealFieldState();
	if (state.ready) renderVisualSealPreview();
});
for (const control of [el.sealColor, el.sealNormal, el.sealInverted]) {
	control.addEventListener("change", () => { if (state.ready) renderVisualSealPreview(); });
}
for (const input of [el.sealTitle, el.sealSubTitle, el.sealCode, el.sealWidthMM]) {
	input.addEventListener("input", scheduleVisualSealPreview);
	input.addEventListener("change", () => { if (state.ready) renderVisualSealPreview(); });
}
el.stampLibraryForm.addEventListener("submit", async event => {
	event.preventDefault();
	const owner = documentTab();
	const draft = tabStampDraft(owner);
	if (draft.submitting || isDocumentBusy(owner)) return;
	draft.submitting = true;
	syncStampActionState();
	el.stampLibraryStatus.textContent = "";
	try {
		if (draft.activeTab === "generator") {
			if (sealPreviewTimer || !draft.sealBytes) await renderVisualSealPreview();
			if (!isForegroundDocument(owner) || !el.stampLibraryPanel.open || !draft.sealBytes) return;
			await insertStampBytesToPage(owner, draft.sealBytes, draft.sealSize.w, draft.sealSize.h, el.sealTitle.value.trim() || "印章");
		} else {
			const sig = await exportSignaturePad();
			if (!isForegroundDocument(owner) || !el.stampLibraryPanel.open) return;
			await insertStampBytesToPage(owner, sig.bytes, sig.widthMM, sig.heightMM, "手写签名");
		}
	} catch (err) {
		if (isForegroundDocument(owner)) el.stampLibraryStatus.textContent = err.message;
	} finally {
		draft.submitting = false;
		if (isForegroundDocument(owner)) syncStampActionState();
	}
});
el.sealDownloadButton.addEventListener("click", () => {
	const draft = tabStampDraft();
	if (draft.sealBytes) downloadBytes(draft.sealBytes, "image/png", `${el.sealTitle.value.trim() || "seal"}.png`);
});
el.signatureClearButton.addEventListener("click", () => { clearSignaturePad(); el.stampLibraryStatus.textContent = ""; });
el.signaturePhotoButton.addEventListener("click", () => { el.signaturePhotoFile.value = ""; el.signaturePhotoFile.click(); });
el.signaturePhotoFile.addEventListener("change", async () => {
	const file = el.signaturePhotoFile.files?.[0];
	if (!file) return;
	const owner = documentTab();
	const draft = tabStampDraft(owner);
	const seq = ++draft.signaturePhotoSeq;
	el.stampLibraryStatus.textContent = "";
	try {
		const raw = await normalizeImageBytes(file);
		if (seq !== draft.signaturePhotoSeq || !isForegroundDocument(owner) || !el.stampLibraryPanel.open) return;
		const res = await callTabWASM(owner, "ofdgoRemoveImageBackground", raw, 225);
		if (seq !== draft.signaturePhotoSeq || !isForegroundDocument(owner) || !el.stampLibraryPanel.open) return;
		const bytes = res?.bytes instanceof Uint8Array ? res.bytes : new Uint8Array(res?.bytes || []);
		if (!bytes.length) throw new Error("抠图结果为空");
		drawSignaturePhotoPreview(owner, bytes, seq, true);
	} catch (err) {
		if (seq !== draft.signaturePhotoSeq || !isForegroundDocument(owner)) return;
		el.stampLibraryStatus.textContent = err.message;
	} finally {
		el.signaturePhotoFile.value = "";
		await releaseNative(file);
	}
});
el.signatureDownloadButton.addEventListener("click", async () => {
	try {
		const sig = await exportSignaturePad();
		downloadBytes(sig.bytes, "image/png", "signature.png");
	} catch (err) {
		el.stampLibraryStatus.textContent = err.message;
	}
});
