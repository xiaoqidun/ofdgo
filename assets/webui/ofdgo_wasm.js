importScripts("./wasm_exec.js");

const YIELD_SLICE_MS = 10;
const RAW_TRANSFER_MIN_BYTES = 32 * 1024;
const WORKER_INSPECTED_OPERATIONS = new Set([
	"ofdgoOpen", "ofdgoOpenSource", "ofdgoCreateDocument", "ofdgoImportImages", "ofdgoLoadSource", "ofdgoRenderPage",
]);
const utf8Encoder = new TextEncoder();
const engines = new Map();
const runtime = {};
const runtimeReady = new Promise((resolve, reject) => { runtime.resolve = resolve; runtime.reject = reject; });
let fontSequence = 0;
let engineMemory = null;

function zeroBuffer(value) {
	if (ArrayBuffer.isView(value)) new Uint8Array(value.buffer, value.byteOffset, value.byteLength).fill(0);
}

function collectTransferables(data) {
	if (!data || typeof data !== "object") return [];
	const buffers = [];
	const seen = new Set();
	const wasmBuffer = engineMemory?.buffer || null;
	const add = view => {
		if (!view || !ArrayBuffer.isView(view) || !view.byteLength) return;
		const buffer = view.buffer;
		if (!(buffer instanceof ArrayBuffer) || buffer === wasmBuffer || seen.has(buffer)) return;
		seen.add(buffer);
		buffers.push(buffer);
	};
	add(data.bytes);
	add(data.__svgBytes);
	const packed = data.__json;
	if (packed && typeof packed === "object") {
		for (const key in packed) add(packed[key]);
	}
	const images = data.images;
	if (Array.isArray(images)) {
		for (let i = 0; i < images.length; i++) add(images[i]?.bytes);
	}
	const fonts = data.fonts;
	if (Array.isArray(fonts)) {
		for (let i = 0; i < fonts.length; i++) add(fonts[i]?.data);
	}
	return buffers;
}

function createYielder(signal, cancelFlag = null) {
	const channel = new MessageChannel();
	const queue = [];
	let closed = false;
	let lastYield = performance.now();
	const runItem = (item, forceAborted) => {
		if (!item || item.settled) return;
		item.settled = true;
		const aborted = forceAborted || !!cancelFlag?.[0] || !!signal?.aborted;
		try {
			if (!forceAborted) item.before?.();
			item.done(item.err?.message || "", aborted);
		} catch (callbackErr) {
			try { item.done(callbackErr?.message || item.err?.message || "操作失败", aborted); } catch {}
		}
	};
	const flush = forceAborted => {
		while (queue.length) runItem(queue.shift(), forceAborted);
	};
	const onAbort = () => {
		if (cancelFlag) cancelFlag[0] = 1;
		flush(true);
	};
	signal?.addEventListener("abort", onAbort, { once: true });
	channel.port1.onmessage = () => {
		lastYield = performance.now();
		if (queue.length) runItem(queue.shift(), false);
	};
	return {
		yield(done, err, before) {
			if (typeof done !== "function") return;
			const aborted = closed || !!cancelFlag?.[0] || !!signal?.aborted;
			if (aborted) {
				try { done(err?.message || "", true); } catch {}
				return;
			}
			if (!err && !before && !queue.length && performance.now() - lastYield < YIELD_SLICE_MS) {
				try { done("", false); } catch {}
				return;
			}
			const item = { done, err, before, settled: false };
			queue.push(item);
			try {
				channel.port2.postMessage(null);
			} catch (postErr) {
				const idx = queue.indexOf(item);
				if (idx >= 0) queue.splice(idx, 1);
				item.err = postErr || err;
				runItem(item, !!cancelFlag?.[0] || !!signal?.aborted);
			}
		},
		close() {
			if (closed) return;
			closed = true;
			signal?.removeEventListener("abort", onAbort);
			flush(true);
			channel.port1.onmessage = null;
			channel.port1.close();
			channel.port2.close();
		}
	};
}

function createCheckpoint(id, cancelFlag, ensureYielder) {
	return {
		id,
		flag: cancelFlag,
		yield: done => ensureYielder().yield(done),
	};
}

function cancelEngineOperation(engine, id) {
	const entry = engine.operations.get(id);
	if (entry) {
		entry.flag[0] = 1;
		entry.controller.abort();
	}
	if (typeof globalThis.ofdgoEngineCancel === "function") {
		try { globalThis.ofdgoEngineCancel(engine.id, id); } catch {}
	}
}

function requestFont(engine, id, signal, name, done) {
	const fontRequests = engine.fontRequests;
	let settled = false;
	const finish = (bytes, error, aborted) => {
		if (settled) return;
		settled = true;
		signal?.removeEventListener("abort", cancel);
		fontRequests.delete(request);
		try { done(bytes, error, aborted); } catch {}
	};
	const cancel = () => finish(null, "", true);
	const request = ++fontSequence;
	if (signal?.aborted) { finish(null, "", true); return; }
	try {
		signal?.addEventListener("abort", cancel, { once: true });
		fontRequests.set(request, result => {
			try {
				finish(result?.bytes ?? null, result?.error || "", !!(result?.aborted || signal?.aborted));
			} catch (err) {
				finish(null, err?.message || "字体加载失败", !!signal?.aborted);
			}
		});
		self.postMessage({ engineID: engine.id, id, type: "font", request, name });
	} catch (err) {
		finish(null, err?.message || "字体请求失败", !!signal?.aborted);
	}
}

async function availableOutput(directory, base, format) {
	for (let suffix = 0; ; suffix++) {
		const stem = suffix ? `${base} (${suffix + 1})` : base;
		const name = format.paged ? stem : `${stem}.${format.extension}`;
		try {
			await directory.getFileHandle(name);
		} catch (err) {
			if (err.name === "NotFoundError") return { stem, name };
			if (err.name !== "TypeMismatchError") throw err;
		}
	}
}

async function handleBatchMessage(engine, { id, name, args }) {
	const operations = engine.operations;
	const postMessage = (data, transfer) => self.postMessage({ ...data, engineID: engine.id }, transfer);
	const operationEntry = operations.get(id);
	const signal = operationEntry.controller.signal;
	const cancelFlag = operationEntry.flag;
	const yielder = createYielder(signal, cancelFlag);
	const checkpoint = createCheckpoint(id, cancelFlag, () => yielder);
	const finish = (done, err) => yielder.yield(done, err);
	const reader = new FileReaderSync();
	const read = file => (offset, size) => new Uint8Array(reader.readAsArrayBuffer(file.slice(offset, offset + size)));
	let output = null;
	let chunks = [];
	let files = [];
	let directory = null;
	let created = null;
	let root = null;
	let current = null;
	let size = 0;
	let credentials = null;
	const write = (bytes, done) => {
		try {
			if (signal.aborted) return finish(done);
			size += bytes.byteLength;
			if (output) Promise.resolve().then(() => output.write(bytes)).then(() => finish(done), err => finish(done, err));
			else { chunks.push(new Blob([bytes])); finish(done); }
		} catch (err) {
			finish(done, err);
		}
	};
	try {
		signal.throwIfAborted();
		let payload;
		if (name === "ofdgoConvertFile") {
			const [file, options, fonts, destination] = args;
			credentials = options.credentials;
			engine.outputFormats ||= JSON.parse(await globalThis.ofdgoEngineCall(engine.id, "ofdgoOutputFormats", null)).data;
			const format = engine.outputFormats.find(item => item.value === options.format);
			if (!format) throw new Error("不支持此格式");
			root = destination;
			const base = options.base.replace(/[<>:"/\\|?*\x00-\x1f]/g, "_").replace(/[. ]+$/g, "") || "document";
			const target = root ? await navigator.locks.request("ofdgo-convert-output", { signal }, async () => {
				signal.throwIfAborted();
				const target = await availableOutput(root, base, format);
				if (format.paged) directory = await root.getDirectoryHandle(target.name, { create: true });
				else { await root.getFileHandle(target.name, { create: true }); directory = root; }
				created = target.name;
				postMessage({ id, type: "output", name: created });
				return target;
			}) : { stem: base, name: format.paged ? base : `${base}.${format.extension}` };
			const boundary = async (action, pageName) => {
				signal.throwIfAborted();
				if (action === "open") {
					const fileName = format.paged ? pageName : target.name;
					current = { name: format.paged ? `${target.stem}/${pageName}` : fileName, mime: format.mime };
					chunks = [];
					if (directory) {
						const handle = await directory.getFileHandle(fileName, { create: true });
						if (!format.paged) {
							created = fileName;
							postMessage({ id, type: "output", name: created });
						}
						current.handle = handle;
						output = await handle.createWritable();
					}
				} else {
					if (output) { await output.close(); output = null; }
					if (options.archive) current.file = current.handle ? await current.handle.getFile() : new File(chunks, pageName, { type: format.mime });
					delete current.handle;
					files.push(current);
					chunks = [];
				}
			};
			payload = await globalThis.ofdgoEngineCall(engine.id, "ofdgoConvertFile", checkpoint, read(file), file.size, options, write,
				(phase, completed, total, done) => {
					try { postMessage({ id, type: "conversion", phase, completed, total, memory: engineMemory.buffer.byteLength }); } catch {}
					finish(done);
				},
				(action, pageName, done) => Promise.resolve().then(() => boundary(action, pageName)).then(() => finish(done), err => finish(done, err)),
				checkpoint, fonts, (name, done) => requestFont(engine, id, signal, name, done));
		} else {
			const [entries, handle, compression] = args;
			if (handle) output = await handle.createWritable();
			payload = await globalThis.ofdgoEngineCall(engine.id, "ofdgoPackFiles", checkpoint, entries.map(entry => ({ name: entry.name, size: entry.file.size })),
				index => read(entries[index].file), write,
				(completed, total, done) => {
					try { postMessage({ id, type: "conversion", phase: "pack", completed, total, memory: engineMemory.buffer.byteLength }); } catch {}
					finish(done);
				},
				checkpoint, compression);
		}
		signal.throwIfAborted();
		const result = typeof payload === "string" ? JSON.parse(payload) : payload;
		if (!result.ok) throw Object.assign(new Error(result.error), { code: result.code });
		if (name === "ofdgoPackFiles") {
			if (output) { await output.close(); output = null; }
			else result.data.blob = new Blob(chunks, { type: "application/zip" });
		} else {
			if (result.data.unchanged && !result.data.bytes) {
				if (output) { await output.abort(); output = null; }
				if (root && created) { await root.removeEntry(created, { recursive: true }); created = null; }
				files = [];
			}
			result.data.files = files;
		}
		result.data.size = size;
		operations.delete(id);
		postMessage({ id, ...result, memory: engineMemory.buffer.byteLength });
	} catch (err) {
		await output?.abort().catch(() => {});
		let message = signal.aborted ? "转换已取消" : err.message;
		if (root && created) {
			try { await root.removeEntry(created, { recursive: true }); }
			catch (cleanupError) { message += `；清理失败：${cleanupError.message}`; }
		}
		postMessage({ id, ok: false, error: message, code: err.code, canceled: signal.aborted, memory: engineMemory.buffer.byteLength });
	} finally {
		zeroBuffer(credentials?.password);
		zeroBuffer(credentials?.key);
		zeroBuffer(credentials?.keyPassword);
		yielder.close();
		operations.delete(id);
	}
}
async function handleMessage(engine, { id, name, args }) {
	const operations = engine.operations;
	const postMessage = (data, transfer) => self.postMessage({ ...data, engineID: engine.id }, transfer);
	let output;
	let saveFile;
	let saveStamp;
	let yielder;
	const operationEntry = operations.get(id);
	const signal = operationEntry?.controller.signal;
	const cancelFlag = operationEntry?.flag || new Uint8Array(1);
	const ensureYielder = () => (yielder ||= createYielder(signal, cancelFlag));
	const checkpoint = createCheckpoint(id, cancelFlag, ensureYielder);
	if (signal?.aborted) {
		operations.delete(id);
		postMessage({ id, ok: false, error: "操作已取消", canceled: true });
		return;
	}
	const cancellable = ["ofdgoPreparePrint", "ofdgoLayoutPrint", "ofdgoPrintSide", "ofdgoPrintPDF", "ofdgoPagesText", "ofdgoResources", "ofdgoPrepareSave", "ofdgoSaveSnapshot", "ofdgoImportDocuments", "ofdgoImportImages", "ofdgoExportImages", "ofdgoOpenSource", "ofdgoExportPage", "ofdgoExportDocument", "ofdgoExportAttachment", "ofdgoExportResource", "ofdgoExportMedia", "ofdgoExportVersion", "ofdgoSaveDocument", "ofdgoSaveSigned", "ofdgoImportPages", "ofdgoProcessFonts"].includes(name);
	const importing = name === "ofdgoImportPages" || name === "ofdgoImportImages" || name === "ofdgoImportDocuments";
	const converting = name === "ofdgoOpenSource";
	const processingFonts = name === "ofdgoProcessFonts";
	const saving = name === "ofdgoSaveDocument" || name === "ofdgoSaveSnapshot" || name === "ofdgoSaveSigned";
	const resources = ["ofdgoPreparePrint", "ofdgoLayoutPrint", "ofdgoPrintSide", "ofdgoPagesText", "ofdgoResources", "ofdgoPrepareSave"].includes(name);
	const searching = name === "ofdgoSearchPage" || name === "ofdgoSearchPages";
	if (engine.convertingSource) {
		const checked = JSON.parse(await globalThis.ofdgoEngineCall(engine.id, "ofdgoCheckDocument", null, name));
		if (!checked.ok) { postMessage({id, ...checked}); operations.delete(id); return; }
	}
	const key = name === "ofdgoOpen" ? args[3]?.key : name === "ofdgoSaveSigned" || name === "ofdgoLoadImport" ? args[1]?.key : null;
	const keyPassword = name === "ofdgoOpen" ? args[3]?.keyPassword : name === "ofdgoSaveSigned" || name === "ofdgoLoadImport" ? args[1]?.keyPassword : null;
	const password = converting ? args[2] : name === "ofdgoSetEncryption" ? args[0]?.password : name === "ofdgoOpen" ? args[3]?.password : name === "ofdgoLoadImport" ? args[1]?.password : name === "ofdgoSaveSigned" ? args[1]?.encryption?.password : null;
	try {
		signal?.throwIfAborted();
		if (["ofdgoOpen", "ofdgoOpenSource", "ofdgoLoadImport"].includes(name) && args[0] instanceof Blob) {
			const source = { file: args[0] }, reader = new FileReaderSync();
			if (name !== "ofdgoLoadImport") engine.source = source;
			args[0] = { size: source.file.size, read: (offset, size) => new Uint8Array(reader.readAsArrayBuffer(source.file.slice(offset, offset + size))) };
		}
		if (name === "ofdgoDetectFormat") {
			const file = args[0], reader = new FileReaderSync();
			args = [(offset, size) => new Uint8Array(reader.readAsArrayBuffer(file.slice(offset, offset + size))), file.size, done => ensureYielder().yield(done)];
		}
		if (name === "ofdgoChangeAttachment" && (args[0] === "add" || args[0] === "replace")) {
			const files = args[3], reader = new FileReaderSync();
			args[3] = index => {
				try { return { bytes: new Uint8Array(reader.readAsArrayBuffer(files[index])) }; }
				catch (err) { return { error: err.message }; }
			};
		}
		if (name === "ofdgoChangeResource" && (args[0] === "add" || args[0] === "replace")) {
			args[4] = new Uint8Array(new FileReaderSync().readAsArrayBuffer(args[4]));
		}
		if (name === "ofdgoImagePreview" && args[0] instanceof Blob) args[0] = new Uint8Array(new FileReaderSync().readAsArrayBuffer(args[0]));
		if (name === "ofdgoImportImages") {
			const files = args[0], reader = new FileReaderSync();
			args[0] = files.map(file => file.name);
			args.push(index => {
				try { return { bytes: new Uint8Array(reader.readAsArrayBuffer(files[index])) }; }
				catch (err) { return { error: err.message }; }
			});
		}
		const chunks = [];
		let size = 0;
		if (cancellable) {
			const finish = (done, err, commit = false) => ensureYielder().yield(done, err, () => {
				if (commit && !signal?.aborted && !err) operations.delete(id);
			});
			if (resources) {
				args.push(done => finish(done));
			} else if (importing || converting) {
				args.push((phase, completed, total, done) => {
					try { postMessage({ id, type: importing ? "import" : "conversion", phase, completed, total }); } catch {}
					finish(done, null, importing && phase === "commit");
				});
				if (converting) args.push((name, done) => requestFont(engine, id, signal, name, done));
			} else if (processingFonts) {
				args.push((phase, completed, total, done) => {
					try { postMessage({ id, type: "fonts", phase, completed, total }); } catch {}
					finish(done);
				});
			} else {
				const destination = args.pop();
				const file = destination?.fileHandle || destination;
				saveFile = file;
				saveStamp = destination?.saveStamp;
				const compression = (saving && name !== "ofdgoSaveSigned" || name === "ofdgoExportVersion") && args.at(-1)?.mode !== undefined ? args.pop() : null;
				const indices = saving ? args.shift() : null;
				if (file) output = await file.createWritable();
				signal.throwIfAborted();
				args.push((bytes, done) => {
					try {
						if (signal.aborted) {
							finish(done);
							return;
						}
						size += bytes.length;
						if (output) {
							Promise.resolve().then(() => output.write(bytes)).then(() => finish(done), (err) => finish(done, err));
						} else {
							chunks.push(new Blob([bytes]));
							finish(done);
						}
					} catch (err) {
						finish(done, err);
					}
				});
				if (name === "ofdgoExportDocument") {
					args.push((completed, total, done) => {
						try { postMessage({ id, type: "export", stage: "pages", completed, total }); } catch {}
						finish(done);
					});
				} else if (name === "ofdgoExportVersion") {
					args.push((phase, completed, total, done) => {
						try { postMessage({ id, type: "export", stage: "prepare", phase, completed, total }); } catch {}
						finish(done);
					}, compression || {mode: 0}, done => finish(done));
				} else if (name === "ofdgoPrintPDF") {
					args.push(done => finish(done));
				} else if (saving) {
					args.push((phase, completed, total, done) => {
						try { postMessage({ id, type: "export", stage: "prepare", phase, completed, total }); } catch {}
						finish(done);
					});
					if (compression || name === "ofdgoSaveSnapshot") args.push(indices, compression || {mode: 0}, done => finish(done));
					else if (indices != null) args.push(indices);
				}
				if (!saving && name !== "ofdgoPrintPDF" && name !== "ofdgoExportVersion" && args.some(value => value?.mode !== undefined)) args.push(done => finish(done));
			}
		}
		if ((engine.convertingSource || engine.hasSource && name === "ofdgoSaveDocument") && name !== "ofdgoOpenSource") {
			const context = await globalThis.ofdgoEngineCall(engine.id, "ofdgoSourceContext", null, (phase, completed, total, done) => {
				try { postMessage({id, type: "conversion", phase, completed, total}); } catch {}
				ensureYielder().yield(done);
			}, (name, done) => requestFont(engine, id, signal, name, done));
			engine.convertingSource = JSON.parse(context).data === true;
		}
		const started = name === "ofdgoOpen" || name === "ofdgoRenderPage" ? performance.now() : null;
		const payload = await globalThis.ofdgoEngineCall(engine.id, name, checkpoint, ...args);
		signal?.throwIfAborted();
		if (typeof payload === "string" && payload.length > RAW_TRANSFER_MIN_BYTES && !cancellable && !WORKER_INSPECTED_OPERATIONS.has(name)) {
			const rawBytes = utf8Encoder.encode(payload);
			const message = { id, __rawResultBytes: rawBytes, memory: engineMemory.buffer.byteLength };
			postMessage(message, [rawBytes.buffer]);
			return;
		}
		const result = typeof payload === "string" ? JSON.parse(payload) : payload;
		if (result.ok && name === "ofdgoOpenSource") engine.convertingSource = engine.hasSource = true;
		if (result.ok && (name === "ofdgoOpen" || name === "ofdgoCreateDocument" || name === "ofdgoImportImages" && Number(args[2]) < 0)) engine.convertingSource = engine.hasSource = false;
		if (result.ok && (name === "ofdgoCreateDocument" || name === "ofdgoImportImages" && Number(args[2]) < 0)) engine.source = null;
		if (result.ok && name === "ofdgoLoadSource" && result.data.done) engine.convertingSource = false;
		if (started !== null && result.ok) result.elapsed = performance.now() - started;
		if (cancellable && !importing && !converting && !processingFonts && !resources && result.ok) {
			result.data.size = size;
			if (name !== "ofdgoExportMedia" && name !== "ofdgoPrintPDF") postMessage({ id, type: "export", stage: "save" });
			if (output) {
				if (saveStamp) {
					const current = await saveFile.getFile();
					if (current.size !== saveStamp.size || current.lastModified !== saveStamp.modified) throw new Error("文件已被修改，请另存");
				}
				signal.throwIfAborted();
				operations.delete(id);
				await output.close();
			} else {
				result.data.blob = new Blob(chunks, { type: result.data.mime });
			}
		} else if (output) {
			await output.abort();
		}
		output = null;
		const transfer = collectTransferables(result.data);
		postMessage({ id, ...result, memory: engineMemory.buffer.byteLength }, transfer);
	} catch (err) {
		await output?.abort().catch(() => {});
		const result = { id, ok: false, error: err.message, errorName: err.name };
		if (signal?.aborted) {
			result.error = resources || searching ? "查询已取消" : importing ? "导入已取消" : converting ? "转换已取消" : processingFonts ? "处理已取消" : cancellable ? "导出已取消" : "操作已取消";
			result.canceled = true;
		}
		postMessage(result);
	} finally {
		zeroBuffer(password);
		zeroBuffer(key);
		zeroBuffer(keyPassword);
		yielder?.close();
		operations.delete(id);
	}
}

function exitWASM(err) {
	runtime.reject(err || new Error("引擎运行中断"));
	self.postMessage({ type: "exit", error: err?.message || "引擎运行中断" });
	self.close();
}

async function loadWASM(module) {
	const go = new Go();
	const instance = await WebAssembly.instantiate(module, go.importObject);
	engineMemory = instance.exports.mem;
	self.postMessage({ type: "progress", phase: "start", text: "正在启动引擎", percent: 58 });
	go.run(instance).then(exitWASM, exitWASM);
	if (!go.exited) {
		runtime.resolve();
	}
}

runtimeReady.catch(() => {});
self.onmessage = ({ data }) => {
	if (data.type === "module") {
		if (data.error) exitWASM(new Error(data.error));
		else loadWASM(data.module).catch(exitWASM);
		return;
	}
	const engineID = data.engineID;
	if (typeof engineID !== "string" || !engineID) {
		self.postMessage({ engineID, id: data.id, ok: false, error: "missing engine ID" });
		return;
	}
	if (data.type === "open") {
		if (engines.has(engineID)) {
			self.postMessage({ engineID, type: "exit", error: "engine already exists" });
			return;
		}
		const engine = { id: engineID, operations: new Map(), fontRequests: new Map(), active: new Set(), closed: false, outputFormats: null };
		engines.set(engineID, engine);
		engine.pending = runtimeReady.then(async () => {
			if (engine.closed) return;
			const opened = JSON.parse(globalThis.ofdgoEngineOpen(engineID));
			if (!opened.ok) throw new Error(opened.error);
			const backends = JSON.parse(await globalThis.ofdgoEngineCall(engineID, "ofdgoRenderBackends", null));
			if (!backends.ok) throw new Error(backends.error);
			if (!engine.closed) self.postMessage({ engineID, type: "ready", backends: backends.data, memory: engineMemory.buffer.byteLength });
		}).catch(error => {
			engine.closed = true;
			self.postMessage({ engineID, type: "exit", error: error.message });
		});
		return;
	}
	const engine = engines.get(engineID);
	if (!engine && data.type === "close") {
		self.postMessage({ engineID, type: "closed" });
		return;
	}
	if (!engine || engine.closed && data.type !== "close") {
		self.postMessage({ engineID, id: data.id, ok: false, error: "unknown or closed engine" });
		return;
	}
	if (data.type === "close") {
		engine.closed = true;
		for (const opId of [...engine.operations.keys()]) cancelEngineOperation(engine, opId);
		for (const resolve of [...engine.fontRequests.values()]) resolve({ bytes: null, error: "", aborted: true });
		engine.fontRequests.clear();
		engine.pending.catch(() => {}).then(async () => {
			await Promise.allSettled([...engine.active]);
			await runtimeReady;
			globalThis.ofdgoEngineClose(engineID);
		}).catch(() => {}).finally(() => {
			engines.delete(engineID);
			self.postMessage({ engineID, type: "closed" });
		});
		return;
	}
	if (data.type === "font") {
		engine.fontRequests.get(data.request)?.(data);
		engine.fontRequests.delete(data.request);
		return;
	}
	if (data.type === "source") {
		if (engine.source && data.file instanceof Blob && data.file.size === engine.source.file.size) engine.source.file = data.file;
		return;
	}
	if (data.type === "cancel") {
		cancelEngineOperation(engine, data.id);
		return;
	}
	engine.operations.set(data.id, { controller: new AbortController(), flag: new Uint8Array(1) });
	engine.pending = engine.pending.then(() => {
		const operation = (data.name === "ofdgoConvertFile" || data.name === "ofdgoPackFiles" ? handleBatchMessage(engine, data) : handleMessage(engine, data)).catch(error => {
			engine.operations.delete(data.id);
			self.postMessage({ engineID, id: data.id, ok: false, error: error.message });
		});
		engine.active.add(operation);
		operation.finally(() => engine.active.delete(operation));
		if (data.name !== "ofdgoSaveSnapshot") return operation;
	});
};
self.postMessage({ type: "module" });
