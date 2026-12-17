"use strict";

function statusLabel(s) { return t("status_" + s) || s; }
function actionLabel(a) { return t("action_" + a) || a; }

let libraries = [];
// Folder review cards are collapsed by default; track the ones the user has
// expanded so the state survives re-renders.
const expandedItems = new Set();
// Items where the user explicitly opened the manual target picker even though
// the AI already resolved a destination (override). Survives re-renders.
const manualTargetItems = new Set();
// While a manual target picker is open, the periodic background reload is paused
// so it never wipes the user's in-progress dropdown selection or typed input.
function pickerOpen() { return manualTargetItems.size > 0; }

// Job kinds the user triggers explicitly. While one of them is queued or running
// the card's controls are locked: the work is already recorded, so a second click
// would either be dropped as a duplicate or fight the worker for the item lock.
// The detect_conflicts scan is deliberately absent — it runs after every plan
// change and must never gray out the card the user is still working in.
const BLOCKING_JOB_KINDS = new Set(["apply_plan", "file_action", "create_folder", "reclassify"]);

// itemBusy reports whether an action the user started is still outstanding. A
// failed job does not count: that one needs a new decision, not more waiting.
function itemBusy(item) {
	return (item.queue_state === "pending" || item.queue_state === "running")
		&& BLOCKING_JOB_KINDS.has(item.queue_kind);
}

function fmtSize(n) {
	if (!n) return "";
	const u = ["B", "KB", "MB", "GB", "TB"];
	let i = 0;
	while (n >= 1024 && i < u.length - 1) { n /= 1024; i++; }
	return `${n.toFixed(i ? 1 : 0)} ${u[i]}`;
}

// Requests are capped so a saturated storage backend can never freeze the UI:
// the backend queues the work anyway, the browser just stops waiting for it.
const REQUEST_TIMEOUT_MS = 15000;

async function api(method, path, body) {
	const opts = { method, headers: {}, signal: AbortSignal.timeout(REQUEST_TIMEOUT_MS) };
	if (body !== undefined) {
		opts.headers["Content-Type"] = "application/json";
		opts.body = JSON.stringify(body);
	}
	let res;
	try {
		res = await fetch("/api" + path, opts);
	} catch (e) {
		setConnected(false);
		throw new Error(e.name === "TimeoutError" ? t("req_timeout") : t("conn_lost"));
	}
	setConnected(true);
	if (res.status === 204) return null;
	const data = await res.json().catch(() => null);
	if (!res.ok) throw new Error(data && data.error ? data.error : "HTTP " + res.status);
	return data;
}

// setConnected drives the header indicator. A failed poll keeps the last known
// data on screen instead of silently presenting it as current.
let connected = true;
function setConnected(ok) {
	if (ok === connected) return;
	connected = ok;
	const badge = document.getElementById("offlineBadge");
	if (badge) badge.hidden = ok;
}

function toast(msg, isError) {
	const el = document.getElementById("toast");
	el.textContent = msg;
	el.classList.toggle("error", !!isError);
	el.classList.add("show");
	setTimeout(() => el.classList.remove("show"), 3000);
}

function el(tag, attrs = {}, children = []) {
	const e = document.createElement(tag);
	for (const [k, v] of Object.entries(attrs)) {
		if (k === "class") e.className = v;
		else if (k === "text") e.textContent = v;
		else e.setAttribute(k, v);
	}
	for (const c of [].concat(children)) {
		if (c) e.appendChild(typeof c === "string" ? document.createTextNode(c) : c);
	}
	return e;
}

function probClass(p) {
	if (p >= 0.9) return "high";
	if (p >= 0.6) return "mid";
	return "low";
}

// ---- Tabs ----
document.querySelectorAll(".tab").forEach((tab) => {
	tab.addEventListener("click", () => {
		document.querySelectorAll(".tab").forEach((t) => t.classList.remove("active"));
		document.querySelectorAll(".panel").forEach((p) => p.classList.remove("active"));
		tab.classList.add("active");
		document.getElementById(tab.dataset.tab).classList.add("active");
		if (tab.dataset.tab === "logs") loadLogs();
		if (tab.dataset.tab === "queue") loadQueue();
	});
});

// The header badge jumps straight to the queue tab.
document.getElementById("queueBadge").addEventListener("click", () => {
	const queueTab = document.querySelector('.tab[data-tab="queue"]');
	if (queueTab) queueTab.click();
});

// Clicking the logo / app name returns to the review queue (home).
document.getElementById("brandHome").addEventListener("click", () => {
	const reviewTab = document.querySelector('.tab[data-tab="review"]');
	if (reviewTab) reviewTab.click();
});

// ---- Items ----
document.getElementById("clearHistoryBtn").addEventListener("click", (event) => clearRecords(event, "history"));
document.getElementById("clearQueueBtn").addEventListener("click", (event) => clearRecords(event, "queue"));

async function clearRecords(event, collection) {
	if (!confirm(t(`clear_${collection}_confirm`))) return;
	const button = event.currentTarget;
	button.disabled = true;
	try {
		const result = await api("DELETE", `/${collection}`);
		toast(t(`${collection}_cleared`).replace("{n}", result.removed));
		await Promise.all([loadItems(), loadQueue(), loadStatus()]);
	} catch (e) {
		toast(e.message, true);
	} finally {
		button.disabled = false;
	}
}

async function loadItems() {
	const items = await api("GET", "/items");
	// Keep a stable order in the review queue: sort by source path so editing an
	// item (which bumps its updated_at) never makes the card jump to the top, and
	// items from the same root folder stay grouped together.
	const review = items
		.filter((i) => i.status === "pending_review" || i.status === "error")
		.sort((a, b) => (a.source_path || "").localeCompare(b.source_path || ""));
	const history = items.filter((i) => !["pending_review", "error"].includes(i.status));

	document.getElementById("reviewCount").textContent = review.length || "";

	const reviewList = document.getElementById("reviewList");
	reviewList.replaceChildren();
	if (review.length === 0) reviewList.appendChild(el("p", { class: "hint", text: t("empty_review") }));
	review.forEach((i) => reviewList.appendChild(reviewCard(i)));

	const historyList = document.getElementById("historyList");
	historyList.replaceChildren();
	if (history.length === 0) historyList.appendChild(el("p", { class: "hint", text: t("empty_history") }));
	history.forEach((i) => historyList.appendChild(historyCard(i)));
}

// queueBadge renders the per-card state of an item's outstanding job, so the
// user always sees whether an action is waiting, running or needs attention.
function queueBadge(item) {
	if (!item.queue_state) return null;
	if (item.queue_state === "running") {
		return el("span", { class: "qbadge running", text: t("q_running") });
	}
	if (item.queue_state === "failed") {
		return el("span", {
			class: "qbadge failed",
			text: t("q_failed"),
			title: item.queue_error || "",
		});
	}
	if (item.queue_retry_in) {
		return el("span", {
			class: "qbadge retry",
			text: t("q_retry_in").replace("{s}", fmtEta(item.queue_retry_in)),
			title: item.queue_error || "",
		});
	}
	return el("span", { class: "qbadge queued", text: t("q_queued") });
}

function fileRows(item, interactive) {
	const box = el("div", { class: "files" });
	const busy = interactive && itemBusy(item);
	(item.files || []).slice(0, 100).forEach((f) => {
		const action = f.action || "keep";
		const isEmpty = !f.rel_path;
		// Show only the file name, not the repeated folder path.
		const name = isEmpty ? t("empty_folder") : f.rel_path.split("/").pop();
		const pct = f.probability ? Math.round(f.probability * 100) + "%" : "";
		const prob = pct ? el("span", { class: "fprob " + probClass(f.probability), text: pct }) : null;
		// Show media metadata (resolution / codec / HDR / source) together with the
		// size in one place so the user can judge quality at a glance.
		const infoBits = [];
		if (f.quality) infoBits.push(f.quality);
		if (!isEmpty && f.size) infoBits.push(fmtSize(f.size));
		const infoStr = infoBits.join(" · ");
		const meta = el("div", { class: "frow-meta" }, [
			el("span", { class: "fname", text: name, title: name }),
			infoStr ? el("span", { class: "fsize", text: infoStr }) : null,
			prob,
			f.conflict ? el("span", { class: "fbadge conflict", text: t("conflict_badge") }) : null,
			f.done ? el("span", { class: "fdone", text: t("done") }) : null,
		]);
		// Show what happens (or happened) to the file. Without this a completed
		// delete looks exactly like an untouched file: both only say "done".
		let targetEl = null;
		if (action === "move") {
			const dir = f.target_path ? f.target_path.substring(0, f.target_path.lastIndexOf("/")) : "";
			targetEl = dir
				? el("div", { class: "frow-target", text: "→ " + dir })
				: el("div", { class: "frow-target none", text: t("no_target") });
		} else if (action === "delete") {
			targetEl = el("div", { class: "frow-target deleted", text: f.done ? t("was_deleted") : t("will_delete") });
		} else if (!isEmpty) {
			targetEl = el("div", { class: "frow-target none", text: t("needs_review") });
		}
		// Action toggles coloured by the AI decision: green=move, red=delete,
		// yellow=review (unsure). Nothing runs here — execution is on "Apply".
		let acts = null;
		if (interactive && !f.done) {
			const btns = [];
			if (!isEmpty) {
				const rev = el("button", { class: "fbtn review" + (action === "keep" ? " on" : ""), text: t("btn_review") });
				rev.addEventListener("click", () => setFileAction(item, f.rel_path, "keep"));
				const mv = el("button", { class: "fbtn move" + (action === "move" ? " on" : ""), text: t("btn_move") });
				mv.addEventListener("click", () => setFileAction(item, f.rel_path, "move"));
				btns.push(rev, mv);
			}
			const del = el("button", { class: "fbtn delete" + (action === "delete" ? " on" : ""), text: t("btn_delete") });
			del.addEventListener("click", () => setFileAction(item, f.rel_path, "delete"));
			btns.push(del);
			btns.forEach((b) => { if (busy) { b.disabled = true; b.title = t("q_busy_hint"); } });
			acts = el("div", { class: "frow-acts" }, btns);
		}
		const info = el("div", { class: "frow-info" }, [meta, targetEl]);
		box.appendChild(el("div", { class: "frow" }, [info, acts]));
		if (interactive && f.conflict) box.appendChild(conflictBlock(item, f));
	});
	return box;
}

// conflictBlock renders a side-by-side comparison of the file about to be moved
// (the new release) and the existing file already in the target, with one-click
// choices to replace it or keep the existing one.
function conflictBlock(item, f) {
	const c = f.conflict;
	const newName = f.rel_path ? f.rel_path.split("/").pop() : "";
	const qLine = (size, quality) => {
		const parts = [];
		if (size) parts.push(fmtSize(size));
		if (quality) parts.push(quality);
		return parts.join(" · ");
	};
	const col = (cls, label, name, size, quality) => el("div", { class: "cf-col " + cls }, [
		el("div", { class: "cf-label", text: label }),
		el("div", { class: "cf-name", text: name, title: name }),
		el("div", { class: "cf-meta", text: qLine(size, quality) }),
	]);
	const replaceBtn = el("button", { class: "btn small", text: t("conflict_replace") });
	replaceBtn.addEventListener("click", () => resolveConflict(item, f.rel_path, "replace"));
	const keepBtn = el("button", { class: "btn small secondary", text: t("conflict_keep") });
	keepBtn.addEventListener("click", () => resolveConflict(item, f.rel_path, "keep"));
	if (itemBusy(item)) {
		[replaceBtn, keepBtn].forEach((b) => { b.disabled = true; b.title = t("q_busy_hint"); });
	}
	return el("div", { class: "frow-conflict" }, [
		el("div", { class: "cf-head", text: "⚠ " + t("conflict_title") }),
		el("div", { class: "cf-hint", text: t("conflict_hint") }),
		el("div", { class: "cf-cols" }, [
			col("new", t("conflict_new"), newName, f.size, c.incoming_quality),
			col("existing", t("conflict_existing"), c.existing_name, c.existing_size, c.existing_quality),
		]),
		el("div", { class: "cf-acts" }, [replaceBtn, keepBtn]),
	]);
}

// resolveConflict records the user's keep/replace decision for a colliding file.
async function resolveConflict(item, relPath, resolution) {
	try {
		await api("POST", `/items/${item.id}/conflict`, { rel_path: relPath, resolution });
		toast(t("conflict_resolved"));
		refreshAll();
	} catch (e) { toast(e.message, true); }
}

// setFileAction stores the planned action for a file (no filesystem change).
async function setFileAction(item, relPath, action) {
	try {
		await api("POST", `/items/${item.id}/file-plan`, { rel_path: relPath, action });
		refreshAll();
	} catch (e) { toast(e.message, true); }
}

// queueAction posts an action that the backend executes in the background. The
// button stays enabled: the work is persisted server-side, so a slow storage
// backend can never leave the UI stuck in a loading state.
async function queueAction(path, okKey) {
	try {
		const res = await api("POST", path);
		toast(res && res.duplicate ? t("q_already_queued") : t(okKey));
		refreshAll();
		loadStatus();
	} catch (e) { toast(e.message, true); }
}

function reviewCard(item) {
	const collapsed = !expandedItems.has(item.id);
	const prob = el("span", { class: "prob " + probClass(item.probability), text: Math.round(item.probability * 100) + "%" });
	const fileCount = (item.files || []).filter((f) => f.rel_path).length;
	const countEl = el("span", { class: "file-count", text: fileCount + " " + (fileCount === 1 ? t("file_one") : t("file_many")) });
	const head = el("div", { class: "card-head collapsible", title: t("collapse_hint") }, [
		el("span", { class: "caret", text: "▾" }),
		el("div", { class: "card-title", text: item.name, title: item.name }),
		queueBadge(item),
		countEl,
		prob,
	]);
	const errBox = item.error_message ? el("div", { class: "card-sub err", text: t("error") + ": " + item.error_message }) : null;

	const files = item.files || [];
	const hasRealFiles = files.some((f) => f.rel_path);
	const needsTarget = files.some((f) => f.action === "move" && !f.target_path && !f.done);
	const hasWork = files.some((f) => (f.action === "move" || f.action === "delete") && !f.done);
	const hasConflict = files.some((f) => f.action === "move" && f.conflict && !f.done);
	// The library picker stays hidden until the user clicks "Set target manually".
	const wantsManual = manualTargetItems.has(item.id);
	const showTargetPicker = hasRealFiles && wantsManual;
	// An action the user already started locks the card until the worker is done,
	// so the queue stays the single source of truth for what is still outstanding.
	const busy = itemBusy(item);
	const children = [head, errBox, fileRows(item, true)];

	// Card actions, left -> right: Apply, Re-check, Reject, Set target manually.
	// Apart from the queue lock only genuine preconditions disable a button —
	// never request latency, since every filesystem action is queued instead.
	const applyBtn = el("button", { class: "btn small", text: t("apply_plan") });
	applyBtn.disabled = busy || !hasWork || needsTarget || hasConflict || dryRunActive;
	if (busy) applyBtn.title = t("q_busy_hint");
	else if (dryRunActive) applyBtn.title = t("whatif_active");
	applyBtn.addEventListener("click", () => queueAction(`/items/${item.id}/confirm`, "q_enqueued"));

	const reBtn = el("button", { class: "btn small secondary", text: t("reanalyze") });
	reBtn.addEventListener("click", () => queueAction(`/items/${item.id}/reclassify`, "q_enqueued"));
	const rejectBtn = el("button", { class: "btn small secondary", text: t("reject") });
	rejectBtn.addEventListener("click", async () => {
		try { await api("POST", `/items/${item.id}/reject`); refreshAll(); }
		catch (e) { toast(e.message, true); }
	});
	const cardActions = [applyBtn, reBtn, rejectBtn];
	if (hasRealFiles) {
		// Toggle the manual library picker below.
		const manualBtn = el("button", { class: "btn small secondary" + (wantsManual ? " active" : ""), text: t("manual_target") });
		manualBtn.addEventListener("click", () => {
			if (manualTargetItems.has(item.id)) manualTargetItems.delete(item.id);
			else manualTargetItems.add(item.id);
			refreshAll();
		});
		cardActions.push(manualBtn);
	}
	// Everything below changes the plan or the item, so the queue lock covers the
	// whole row; Apply keeps its own reason when it has one.
	if (busy) {
		[reBtn, rejectBtn, ...cardActions.slice(3)].forEach((b) => { b.disabled = true; b.title = t("q_busy_hint"); });
	}
	children.push(el("div", { class: "card-actions" }, cardActions));

	// Manual target picker — revealed by "Set target manually"; collapses again
	// once a target has been set or a folder created.
	if (showTargetPicker) {
		const libSelect = el("select");
		libSelect.appendChild(el("option", { value: "", text: t("choose_lib") }));
		libraries.forEach((l) => libSelect.appendChild(el("option", { value: String(l.id), text: `${l.name} (${l.kind})` })));
		const subSelect = el("select", { style: "display:none" });
		const applyTarget = async (subFolder) => {
			const libId = parseInt(libSelect.value, 10);
			if (!libId) return;
			try {
				await api("POST", `/items/${item.id}/target`, { library_id: libId, sub_folder: subFolder || "" });
				toast(t("target_set")); refreshAll();
			} catch (e) { toast(e.message, true); }
		};
		// Movies land in the library root; series/documentary libraries use per-title
		// sub-folders, so offer their existing folders for selection. The per-library
		// use_subfolders flag controls this (overridable in library settings).
		const isFlat = (lib) => !!lib && !lib.use_subfolders;
		// subOf derives the sub-folder the item's target already points at (relative
		// to the library), so the dropdown can reflect it after a refresh.
		const subOf = (lib) => {
			if (!lib || !item.target_path) return "";
			const prefix = lib.path + "/";
			return item.target_path.startsWith(prefix) ? item.target_path.slice(prefix.length) : "";
		};
		const loadSub = async (lib, selected) => {
			subSelect.replaceChildren();
			if (!lib || isFlat(lib)) { subSelect.style.display = "none"; return; }
			subSelect.style.display = "";
			subSelect.appendChild(el("option", { value: "", text: t("choose_folder") }));
			let folders = [];
			try {
				folders = await api("GET", `/libraries/${lib.id}/folders`);
			} catch (e) {
				// Surface the failure: an empty dropdown otherwise looks like the
				// library genuinely has no sub-folders.
				toast(e.message, true);
			}
			folders.forEach((f) => subSelect.appendChild(el("option", { value: f, text: f })));
			// Reflect the already-chosen folder so the dropdown stays consistent with
			// the applied target path.
			if (selected && [...subSelect.options].some((o) => o.value === selected)) subSelect.value = selected;
		};
		libSelect.addEventListener("change", async () => {
			const lib = libraries.find((l) => String(l.id) === libSelect.value);
			await loadSub(lib);
			// A flat (movie) library has no sub-folder to choose, so selecting it
			// targets the library root immediately — no extra click.
			if (isFlat(lib)) applyTarget("");
		});
		// Picking an existing series folder applies the target immediately too.
		subSelect.addEventListener("change", () => { if (subSelect.value) applyTarget(subSelect.value); });
		// Pre-select the current/suggested library, load its folders and reflect the
		// sub-folder the item already targets — WITHOUT applying (rendering never sets).
		const preLib = item.target_library_id || item.suggested_library_id;
		if (preLib && libraries.some((l) => l.id === preLib)) {
			const lib = libraries.find((l) => l.id === preLib);
			libSelect.value = String(preLib);
			loadSub(lib, subOf(lib));
		}
		children.push(el("div", { class: "card-actions" }, [
			el("span", { class: "picker-label", text: t("manual_target_label") }),
			libSelect, subSelect,
		]));
		// Second row: create a NEW folder under the selected library. Pre-filled
		// with the AI suggestion when there is one.
		const newFolder = el("input", { type: "text", class: "newfolder", "data-i18n-ph": "new_folder_ph", placeholder: t("new_folder_ph") });
		if (item.suggested_folder) newFolder.value = item.suggested_folder;
		const createBtn = el("button", { class: "btn small", text: t("create_folder") });
		createBtn.addEventListener("click", async () => {
			const libId = parseInt(libSelect.value, 10);
			if (!libId) return toast(t("need_lib"), true);
			const folder = newFolder.value.trim();
			if (!folder) return toast(t("need_folder"), true);
			try {
				const res = await api("POST", `/items/${item.id}/create-folder`, { library_id: libId, folder });
				manualTargetItems.delete(item.id);
				toast(res && res.duplicate ? t("q_already_queued") : t("q_enqueued"));
				refreshAll();
				loadStatus();
			} catch (e) { toast(e.message, true); }
		});
		children.push(el("div", { class: "card-actions newfolder-row" }, [
			el("span", { class: "picker-label", text: t("new_folder_label") }),
			newFolder, createBtn,
		]));
		// Retargeting an item whose action is already running would race the
		// worker for the item lock, so the picker follows the same queue lock.
		if (busy) {
			[libSelect, subSelect, newFolder, createBtn].forEach((c) => {
				c.disabled = true;
				c.title = t("q_busy_hint");
			});
		}
	}

	const card = el("div", { class: "card" + (collapsed ? " collapsed" : "") }, children);
	head.addEventListener("click", () => {
		const nowCollapsed = card.classList.toggle("collapsed");
		if (nowCollapsed) expandedItems.delete(item.id);
		else expandedItems.add(item.id);
	});
	return card;
}

function historyCard(item) {
	const prob = el("span", { class: "prob " + probClass(item.probability), text: Math.round(item.probability * 100) + "%" });
	const head = el("div", { class: "card-head" }, [
		el("div", { class: "card-title", text: item.name, title: item.name }),
		el("span", { class: "status", text: statusLabel(item.status) }),
	]);
	const target = item.target_path ? el("div", { class: "card-sub", text: "→ " + item.target_path }) : null;
	const meta = el("div", { class: "card-sub" }, [prob, " · " + (item.detected_type || "?")]);

	const delBtn = el("button", { class: "btn small secondary", text: t("remove_entry") });
	delBtn.addEventListener("click", async () => {
		try {
			await api("DELETE", `/items/${item.id}`);
			refreshAll();
		} catch (e) {
			toast(e.message, true);
		}
	});

	return el("div", { class: "card" }, [head, meta, target, fileRows(item, false), el("div", { class: "card-actions" }, [delBtn])]);
}

// ---- Sources ----
let folderNotes = {};

async function loadFolderNotes() {
	const notes = (await api("GET", "/folder-notes")) || [];
	folderNotes = {};
	notes.forEach((n) => { folderNotes[n.path] = n.description; });
}

function descRow(path) {
	const input = el("input", { type: "text", class: "folder-desc", "data-i18n-ph": "desc_ph", placeholder: t("desc_ph") });
	input.value = folderNotes[path] || "";
	const save = el("button", { class: "btn small", type: "button", "data-i18n": "save", text: t("save") });
	save.addEventListener("click", async () => {
		try {
			await api("PUT", "/folder-notes", { path, description: input.value.trim() });
			folderNotes[path] = input.value.trim();
			toast(t("desc_saved"));
		} catch (e) {
			toast(e.message, true);
		}
	});
	return el("div", { class: "desc-row" }, [input, save]);
}

async function loadSources() {
	const sources = await api("GET", "/sources");
	const list = document.getElementById("sourceList");
	list.replaceChildren();
	(sources || []).forEach((s) => {
		const del = el("button", { class: "btn small danger", text: t("remove") });
		del.addEventListener("click", async () => {
			try {
				await api("DELETE", `/sources/${s.id}`);
				loadSources();
			} catch (e) {
				toast(e.message, true);
			}
		});
		list.appendChild(el("li", {}, [el("span", { text: s.path }), del]));
	});
	document.getElementById("addSourceBtn").textContent = (sources && sources.length) ? t("source_change") : t("source_add");
}

document.getElementById("addSourceBtn").addEventListener("click", () => openPicker("source"));

// ---- Libraries ----
async function loadLibraries() {
	await loadFolderNotes();
	libraries = (await api("GET", "/libraries")) || [];
	const list = document.getElementById("libraryList");
	list.replaceChildren();
	libraries.forEach((l) => {
		const del = el("button", { class: "btn small danger", text: t("remove") });
		del.addEventListener("click", async () => {
			try {
				await api("DELETE", `/libraries/${l.id}`);
				loadLibraries();
			} catch (e) {
				toast(e.message, true);
			}
		});
		const subChk = el("input", { type: "checkbox" });
		subChk.checked = !!l.use_subfolders;
		subChk.addEventListener("change", async () => {
			try {
				await api("PUT", `/libraries/${l.id}`, { use_subfolders: subChk.checked });
				l.use_subfolders = subChk.checked;
			} catch (e) { toast(e.message, true); subChk.checked = !subChk.checked; }
		});
		list.appendChild(el("li", { class: "folder-item" }, [
			el("div", { class: "folder-head" }, [
				el("span", {}, [el("strong", { text: l.name }), el("span", { class: "meta", text: ` ${l.kind} · ${l.path}` })]),
				del,
			]),
			el("label", { class: "lib-check" }, [subChk, el("span", { text: t("lib_use_subfolders") })]),
			descRow(l.path),
		]));
	});
}

document.getElementById("addLibraryBtn").addEventListener("click", () => openPicker("library"));


// ---- Settings ----
let dryRunActive = false;
let foundryEnabled = false;
let foundryDeployments = [];
let foundryStatus = null;
let selectedDeployment = "";
let selectedAccount = "";

// A deployment name is unique only within its account, so the list value
// carries both. Neither part contains a slash.
const depKey = (account, name) => `${account}/${name}`;

// resolveSelection finds the account of a selection stored without one: the
// anchor account first, then the only account that has a deployment of that name.
function resolveSelection(account, name) {
	if (account || !name) return account;
	const matches = foundryDeployments.filter((d) => d.name === name);
	const anchor = (foundryStatus?.accounts || []).find((a) => a.anchor);
	const onAnchor = matches.find((d) => anchor && d.account === anchor.name);
	if (onAnchor) return onAnchor.account;
	if (matches.length === 1) return matches[0].account;
	return anchor ? anchor.name : "";
}

async function loadSettings() {
	const s = await api("GET", "/settings");
	document.getElementById("aiBaseUrl").value = s.ai_base_url || "";
	document.getElementById("aiModel").value = s.ai_model || "";
	document.getElementById("aiApiVersion").value = s.ai_api_version || "";
	document.getElementById("threshold").value = Math.round((s.threshold ?? 0.9) * 100);
	document.getElementById("thresholdValue").textContent = Math.round((s.threshold ?? 0.9) * 100) + "%";
	document.getElementById("autoMove").checked = !!s.auto_move;
	document.getElementById("aiContext").value = (s.ai_context || "");
	document.getElementById("ignorePatterns").value = (s.ignore_patterns || "");
	document.getElementById("keyHint").textContent = s.has_api_key ? t("key_saved") : t("key_unset");
	applyDryRun(!!s.dry_run);
	selectedDeployment = s.ai_model || "";
	selectedAccount = s.ai_account || "";
	// Azure discovery can take seconds, so the rest of the page must not wait
	// for it. The deployment list fills in as soon as the answer arrives.
	loadFoundry(false).catch((e) => toast(e.message, true));
}

// loadFoundry reports whether the AI endpoint is discovered from Azure and, if
// so, which chat deployments the configured identity may use.
async function loadFoundry(force) {
	const meta = document.getElementById("foundryMeta");
	if (force) meta.textContent = t("ai_deployments_loading");
	const status = await api(force ? "POST" : "GET", force ? "/foundry/refresh" : "/foundry");
	foundryEnabled = !!status.enabled;
	foundryDeployments = status.deployments || [];
	document.getElementById("foundryBlock").hidden = !foundryEnabled;
	document.getElementById("refreshFoundryBtn").hidden = !foundryEnabled;
	document.getElementById("manualBlock").hidden = foundryEnabled;
	if (foundryEnabled) renderDeployments(status);
}

function renderDeployments(status) {
	foundryStatus = status;
	selectedAccount = resolveSelection(selectedAccount, selectedDeployment);
	const select = document.getElementById("aiDeployment");
	select.replaceChildren(el("option", { value: "", text: t("ai_deployment_none") }));
	foundryDeployments.forEach((d) => {
		const model = d.model_name && d.model_name !== d.name ? ` · ${d.model_name}` : "";
		const reasoning = d.reasoning ? ` · ${t("ai_reasoning")}` : "";
		select.appendChild(el("option", {
			value: depKey(d.account, d.name), text: `${d.name} · ${d.account}${model}${reasoning}`,
		}));
	});
	// A stored deployment that Azure no longer offers must stay visible, so the
	// field never silently changes what the next scan will use.
	const selectedKey = depKey(selectedAccount, selectedDeployment);
	if (selectedDeployment && !foundryDeployments.some((d) => depKey(d.account, d.name) === selectedKey)) {
		const where = selectedAccount ? ` · ${selectedAccount}` : "";
		select.appendChild(el("option", {
			value: selectedKey,
			text: `${selectedDeployment}${where} · ${t("ai_deployment_missing")}`,
		}));
	}
	select.value = selectedDeployment ? selectedKey : "";

	const meta = document.getElementById("foundryMeta");
	const accounts = status.accounts || [];
	meta.textContent = status.endpoint
		? `${status.endpoint} · ${t("ai_deployment_count")
			.replace("{n}", foundryDeployments.length).replace("{a}", accounts.length)}`
		: (status.resource_id || "");
	const error = document.getElementById("foundryError");
	error.hidden = !status.error;
	error.textContent = status.error || "";

	const warnings = document.getElementById("foundryWarnings");
	warnings.replaceChildren(...(status.warnings || []).map((w) => {
		const text = t("ai_warn_" + w.code);
		const known = text !== "ai_warn_" + w.code;
		return el("li", { text: known ? text.replace("{account}", w.account || "") : w.message });
	}));
	warnings.hidden = !warnings.children.length;
}

document.getElementById("refreshFoundryBtn").addEventListener("click", async (event) => {
	const button = event.currentTarget;
	button.disabled = true;
	try {
		await loadFoundry(true);
	} catch (e) {
		toast(e.message, true);
	} finally {
		button.disabled = false;
	}
});

// The endpoint is tested as it is stored, so the pending edits are saved first.
document.getElementById("testAiBtn").addEventListener("click", async (event) => {
	const button = event.currentTarget;
	const result = document.getElementById("aiTestResult");
	button.disabled = true;
	result.className = "test-result";
	result.textContent = t("ai_test_running");
	try {
		clearTimeout(saveTimer);
		await saveSettings(true);
		const answer = await api("POST", "/ai/test");
		result.classList.add(answer.ok ? "ok" : "bad");
		result.textContent = answer.ok
			? t("ai_test_ok").replace("{ms}", answer.duration_ms ?? 0)
			: `${t("ai_test_failed")} ${answer.error || ""}`.trim();
	} catch (e) {
		result.classList.add("bad");
		result.textContent = `${t("ai_test_failed")} ${e.message}`.trim();
	} finally {
		button.disabled = false;
	}
});

function applyDryRun(enabled) {
	dryRunActive = enabled;
	document.getElementById("dryRun").checked = enabled;
	document.getElementById("dryRunBadge").hidden = !enabled;
}

document.getElementById("dryRun").addEventListener("change", async (e) => {
	const enabled = e.target.checked;
	try {
		await api("PUT", "/dry-run", { enabled });
		applyDryRun(enabled);
		toast(enabled ? t("whatif_on") : t("whatif_off"));
	} catch (err) {
		e.target.checked = !enabled;
		toast(err.message, true);
	}
});

document.getElementById("threshold").addEventListener("input", (e) => {
	document.getElementById("thresholdValue").textContent = e.target.value + "%";
});

async function saveSettings(silent) {
	// In Foundry mode the list value is "<account>/<deployment>".
	let model = "", account = "";
	if (foundryEnabled) {
		const value = document.getElementById("aiDeployment").value;
		const slash = value.indexOf("/");
		account = value.slice(0, slash);
		model = value.slice(slash + 1);
	} else {
		model = document.getElementById("aiModel").value.trim();
	}
	const body = {
		ai_base_url: document.getElementById("aiBaseUrl").value.trim(),
		ai_model: model,
		ai_account: account,
		ai_api_version: document.getElementById("aiApiVersion").value.trim(),
		threshold: parseInt(document.getElementById("threshold").value, 10) / 100,
		auto_move: document.getElementById("autoMove").checked,
		ai_context: document.getElementById("aiContext").value,
		ignore_patterns: document.getElementById("ignorePatterns").value,
	};
	const key = document.getElementById("aiApiKey").value;
	if (key) body.ai_api_key = key;
	try {
		await api("PUT", "/settings", body);
		selectedDeployment = body.ai_model;
		selectedAccount = body.ai_account;
		if (key) {
			document.getElementById("aiApiKey").value = "";
			document.getElementById("keyHint").textContent = t("key_saved");
		}
		if (!silent) toast(t("saved"));
	} catch (err) {
		// A silent save is reported by its caller, which shows the reason next
		// to the button instead of raising a second toast.
		if (!silent) toast(err.message, true);
		throw err;
	}
}

let saveTimer;
function autoSave() {
	clearTimeout(saveTimer);
	saveTimer = setTimeout(() => saveSettings().catch(() => {}), 600);
}

["aiBaseUrl", "aiModel", "aiApiVersion", "aiContext", "ignorePatterns"].forEach((id) =>
	document.getElementById(id).addEventListener("input", autoSave));
document.getElementById("aiApiKey").addEventListener("change", () => saveSettings().catch(() => {}));
document.getElementById("aiDeployment").addEventListener("change", () => saveSettings().catch(() => {}));
document.getElementById("autoMove").addEventListener("change", () => saveSettings().catch(() => {}));
document.getElementById("threshold").addEventListener("change", () => saveSettings().catch(() => {}));

// ---- Scan ----
document.getElementById("scanBtn").addEventListener("click", async () => {
	try {
		await api("POST", "/scan");
		toast(t("scan_started"));
		loadStatus();
		setTimeout(loadItems, 1500);
	} catch (e) {
		toast(e.message, true);
	}
});

// ---- Logs ----
function fmtLog(line) {
	try {
		const o = JSON.parse(line);
		const t = (o.time || "").replace("T", " ").slice(0, 19);
		const lvl = (o.level || "").padEnd(5);
		const rest = Object.entries(o).filter(([k]) => !["time", "level", "msg"].includes(k))
			.map(([k, v]) => `${k}=${v}`).join(" ");
		return `${t} ${lvl} ${o.msg || ""}${rest ? "  " + rest : ""}`;
	} catch { return line; }
}

async function loadLogs() {
	try {
		const data = await api("GET", "/logs");
		const out = document.getElementById("logOutput");
		out.textContent = (data.lines || []).map(fmtLog).join("\n");
		if (document.getElementById("logAutoScroll").checked) out.scrollTop = out.scrollHeight;
	} catch (e) { /* ignore */ }
}

// Change the log level from either the Logs tab or the Settings page, keeping
// both dropdowns in sync.
async function setLogLevel(level) {
	try {
		await api("PUT", "/log-level", { level });
		const ls = document.getElementById("logLevel");
		const ss = document.getElementById("logLevelSettings");
		if (ls) ls.value = level;
		if (ss) ss.value = level;
		toast(t("log_level_set") + " " + level.toUpperCase());
		if (document.getElementById("logs").classList.contains("active")) loadLogs();
	} catch (err) { toast(err.message, true); }
}
document.getElementById("logLevel").addEventListener("change", (e) => setLogLevel(e.target.value));
document.getElementById("logLevelSettings").addEventListener("change", (e) => setLogLevel(e.target.value));
document.getElementById("logClear").addEventListener("click", () => {
	document.getElementById("logOutput").textContent = "";
});
setInterval(() => { if (document.getElementById("logs").classList.contains("active")) loadLogs(); }, 3000);

async function refreshAll() {
	// The deployment labels are built in JavaScript, so a language switch has to
	// rebuild them from the last discovery instead of leaving them translated.
	if (foundryEnabled && foundryStatus) renderDeployments(foundryStatus);
	await loadLibraries();
	await loadItems();
}

async function loadVersion() {
	try {
		const v = await api("GET", "/version");
		document.getElementById("aboutVersion").textContent = v.version + (v.channel && v.channel !== "local" ? ` (${v.channel})` : "");
		document.getElementById("aboutCommit").textContent = v.commit || "–";
		document.getElementById("aboutDate").textContent = v.date || "–";
		document.getElementById("aboutGo").textContent = v.go_version || "–";
		document.getElementById("footerVersion").textContent = v.version || "dev";
	} catch (_) { /* ignore */ }
}

// ---- Scan status (header) ----
let scanWasActive = false;
function fmtEta(s) {
	if (s <= 0) return "";
	if (s < 60) return `${s}s`;
	return `${Math.floor(s / 60)}m ${s % 60}s`;
}
async function loadStatus() {
	try {
		const p = await api("GET", "/status");
		const phaseEl = document.getElementById("scanPhase");
		const curEl = document.getElementById("scanCurrent");
		const bar = document.getElementById("scanBar");
		const meta = document.getElementById("scanMeta");
		if (p.active) {
			let label = t("phase_scanning");
			if (p.phase === "classifying") label = t("phase_classifying");
			else if (p.phase === "moving") label = t("phase_moving");
			const withProgress = p.phase === "classifying" || p.phase === "moving";
			phaseEl.textContent = label;
			phaseEl.className = "scan-phase busy";
			curEl.textContent = (withProgress && p.current) ? "· " + p.current : "";
			bar.hidden = !withProgress || !p.total;
			document.getElementById("scanBarFill").style.width = (p.percent || 0) + "%";
			const eta = p.eta_seconds ? ` · ${t("scan_eta")} ${fmtEta(p.eta_seconds)}` : "";
			meta.textContent = (withProgress && p.total) ? `${p.done}/${p.total} · ${p.percent || 0}%${eta}` : "";
			scanWasActive = true;
		} else {
			phaseEl.textContent = t("phase_idle");
			phaseEl.className = "scan-phase idle";
			curEl.textContent = "";
			bar.hidden = true;
			meta.textContent = "";
			if (scanWasActive && !pickerOpen()) { scanWasActive = false; loadItems(); }
		}
		// Filesystem-operations health label.
		const fsLabel = document.getElementById("fsLabel");
		fsLabel.classList.toggle("ok", !!p.fs_writable);
		fsLabel.classList.toggle("bad", !p.fs_writable);
		fsLabel.title = p.fs_message || (p.fs_writable ? t("fs_ok") : t("fs_bad"));
		document.getElementById("fsText").textContent = p.fs_writable ? t("fs_ok") : t("fs_bad");
		renderQueueBadge(p);
		syncCardsWithQueue(p);
		renderSourceRefresh(p.source_refresh);
	} catch (_) {
		// Keep the last known status on screen; the offline badge already tells
		// the user the values may be stale.
	}
}

let lastSourceRefresh = "";
function renderSourceRefresh(refresh) {
	if (!refresh) return;
	const warning = document.getElementById("filesystemError");
	warning.hidden = !refresh.running && !refresh.error;
	warning.textContent = refresh.error
		? `${t("refresh_failed")} ${refresh.error}`
		: refresh.running ? t("refresh_running") : "";
	if (refresh.finished_at && refresh.finished_at !== lastSourceRefresh && !pickerOpen()) {
		lastSourceRefresh = refresh.finished_at;
		loadItems().catch((e) => toast(e.message, true));
		if (document.getElementById("queue").classList.contains("active")) loadQueue();
	}
}

// syncCardsWithQueue refreshes the review list as soon as the number of open jobs
// changes. The list itself only polls every 10s, which would leave a card locked
// long after its job finished; this status poll runs every 1.5s, so the buttons
// come back about as quickly as the work completes.
let lastOpenJobs = null;
function syncCardsWithQueue(p) {
	const open = (p.queue_pending || 0) + (p.queue_running || 0);
	const changed = lastOpenJobs !== null && open !== lastOpenJobs;
	lastOpenJobs = open;
	// A picker in mid-edit must not be re-rendered underneath the user.
	if (changed && !pickerOpen()) loadItems().catch(() => {});
}

// renderQueueBadge shows how much work is still outstanding, so a user who
// clicked several buttons can see that nothing was lost.
function renderQueueBadge(p) {	const open = (p.queue_pending || 0) + (p.queue_running || 0);
	const failed = p.queue_failed || 0;
	const badge = document.getElementById("queueBadge");
	const count = document.getElementById("queueCount");
	badge.hidden = open === 0 && failed === 0 && !p.queue_paused;
	badge.classList.toggle("paused", !!p.queue_paused);
	badge.classList.toggle("failed", failed > 0);
	let label = t("q_open").replace("{n}", open);
	if (failed > 0) label += " · " + t("q_failed_n").replace("{n}", failed);
	if (p.queue_paused) label = t("q_paused") + " · " + label;
	document.getElementById("queueBadgeText").textContent = label;
	badge.title = p.queue_paused ? (p.fs_message || t("q_paused")) : label;
	count.textContent = open + failed || "";
}

// ---- Queue tab ----
async function loadQueue() {
	let data;
	try {
		data = await api("GET", "/queue");
	} catch (e) {
		toast(e.message, true);
		return;
	}
	const paused = document.getElementById("queuePaused");
	paused.hidden = !data.paused;
	paused.textContent = data.paused ? t("q_paused_hint") + (data.message ? " (" + data.message + ")" : "") : "";

	const list = document.getElementById("queueList");
	list.replaceChildren();
	if (!data.jobs || data.jobs.length === 0) {
		list.appendChild(el("p", { class: "hint", text: t("q_empty") }));
		return;
	}
	data.jobs.forEach((job) => list.appendChild(jobCard(job)));
}

function jobCard(job) {
	const state = el("span", { class: "qbadge " + job.status, text: t("q_state_" + job.status) || job.status });
	const title = el("div", { class: "card-title", text: job.item_name || "#" + job.item_id, title: job.item_name || "" });
	const kind = el("span", { class: "qkind", text: t("q_kind_" + job.kind) || job.kind });
	const head = el("div", { class: "card-head" }, [title, kind, state]);

	const bits = [];
	if (job.payload && job.payload.rel_path) bits.push(job.payload.rel_path.split("/").pop());
	if (job.payload && job.payload.folder) bits.push(job.payload.folder);
	if (job.attempts > 0) bits.push(t("q_attempts").replace("{n}", job.attempts));
	if (job.status === "pending" && job.attempts > 0) {
		const wait = Math.round((new Date(job.run_after) - Date.now()) / 1000);
		if (wait > 0) bits.push(t("q_retry_in").replace("{s}", fmtEta(wait)));
	}
	const meta = bits.length ? el("div", { class: "card-sub", text: bits.join(" · ") }) : null;
	const err = job.last_error ? el("div", { class: "card-sub err", text: job.last_error }) : null;

	const actions = [];
	if (job.status === "failed") {
		const retry = el("button", { class: "btn small", text: t("q_retry") });
		retry.addEventListener("click", async () => {
			try { await api("POST", `/queue/${job.id}/retry`); toast(t("q_enqueued")); loadQueue(); }
			catch (e) { toast(e.message, true); }
		});
		actions.push(retry);
	}
	if (job.status !== "running") {
		const drop = el("button", { class: "btn small secondary", text: t("q_cancel") });
		drop.addEventListener("click", async () => {
			try { await api("DELETE", `/queue/${job.id}`); loadQueue(); }
			catch (e) { toast(e.message, true); }
		});
		actions.push(drop);
	}
	return el("div", { class: "card" }, [
		head, meta, err,
		actions.length ? el("div", { class: "card-actions" }, actions) : null,
	]);
}

// ---- Folder picker modal (sources & libraries) ----
let pickerMode = "source";
let pickerCurrent = "";
let pickerParent = "";

async function openPicker(mode) {
	pickerMode = mode;
	document.getElementById("pickerTitle").textContent =
		mode === "library" ? t("picker_lib") : t("picker_source");
	document.getElementById("libFields").hidden = mode !== "library";
	document.getElementById("pickerDescLabel").hidden = mode !== "library";
	document.getElementById("pickerDesc").value = "";
	document.getElementById("libName").value = "";
	document.getElementById("libKind").value = "movie";
	document.getElementById("libUseSubfolders").checked = false; // movie default: library root
	document.getElementById("pickerModal").hidden = false;
	await pickerLoad("");
}

function closePicker() {
	document.getElementById("pickerModal").hidden = true;
}

// Default the sub-folder checkbox from the chosen kind (movies land in the root).
document.getElementById("libKind").addEventListener("change", (e) => {
	document.getElementById("libUseSubfolders").checked = e.target.value !== "movie";
});

async function pickerLoad(path) {
	const q = path ? "?path=" + encodeURIComponent(path) : "";
	const data = await api("GET", "/browse" + q);
	pickerCurrent = data.path;
	pickerParent = data.parent;
	document.getElementById("pickerPath").textContent = data.path;
	document.getElementById("pickerSelectedPath").textContent = data.path;
	document.getElementById("pickerUp").disabled = data.at_root;
	if (pickerMode === "library") {
		const base = data.path.split("/").filter(Boolean).pop() || "";
		document.getElementById("libName").value = base;
	}
	const list = document.getElementById("pickerList");
	list.replaceChildren();
	if (data.entries.length === 0) list.appendChild(el("li", { class: "hint", text: t("no_subfolders") }));
	data.entries.forEach((entry) => {
		const open = el("button", { class: "btn small secondary folder-open", type: "button", text: "📁 " + entry.name });
		open.addEventListener("click", () => pickerLoad(entry.path));
		list.appendChild(el("li", { class: "browse-item" }, [open]));
	});
}

document.getElementById("pickerUp").addEventListener("click", () => { if (pickerParent) pickerLoad(pickerParent); });
document.getElementById("pickerCancel").addEventListener("click", closePicker);

document.getElementById("pickerConfirm").addEventListener("click", async () => {
	const path = pickerCurrent;
	const desc = document.getElementById("pickerDesc").value.trim();
	try {
		if (pickerMode === "source") {
			const existing = (await api("GET", "/sources")) || [];
			for (const s of existing) await api("DELETE", `/sources/${s.id}`);
			await api("POST", "/sources", { path });
			await loadSources();
			toast(t("source_set"));
		} else {
			const name = document.getElementById("libName").value.trim();
			const kind = document.getElementById("libKind").value;
			const useSubfolders = document.getElementById("libUseSubfolders").checked;
			if (!name) return toast(t("need_name"), true);
			await api("POST", "/libraries", { name, kind, path, use_subfolders: useSubfolders });
			if (desc) await api("PUT", "/folder-notes", { path, description: desc });
			await loadLibraries();
			toast(t("lib_created"));
		}
		closePicker();
	} catch (err) {
		toast(err.message, true);
	}
});

async function init() {
	document.getElementById("langSelect").value = currentLang();
	document.getElementById("langSelect").addEventListener("change", (e) => {
		setLang(e.target.value);
		refreshAll();
	});
	applyI18n();
	loadVersion();
	loadStatus();
	try {
		await loadSettings();
		await loadSources();
		await loadLibraries();
		await loadItems();
		try {
			const lvl = await api("GET", "/log-level");
			const level = lvl.level || "info";
			document.getElementById("logLevel").value = level;
			document.getElementById("logLevelSettings").value = level;
		} catch (_) { /* ignore */ }
		try {
			const root = await api("GET", "/browse");
			document.getElementById("rootHint").textContent = root.path;
		} catch (_) { /* ignore */ }
	} catch (e) {
		toast(e.message, true);
	}
	setInterval(() => {
		if (pickerOpen()) return;
		// A failed refresh keeps the last rendered state; the offline badge in
		// the header signals that it may be stale.
		loadItems().catch(() => {});
	}, 10000);
	setInterval(loadStatus, 1500);
	setInterval(() => {
		if (document.getElementById("queue").classList.contains("active")) loadQueue();
	}, 3000);
}

init();
