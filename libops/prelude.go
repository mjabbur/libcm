package libops

// jsPrelude is a thin JS composition layer evaluated once during libops.Bind.
// It wires callback-driven composition helpers (batch, sequence, parallel) and
// wraps groupBy/dedupe so string keys execute in pure-Go @leaf ops while JS
// callback functions execute seamlessly in the VM.
const jsPrelude = `
(function () {
	const __groupByKey = lib.__groupByKey;
	const __dedupeKey = lib.__dedupeKey;
	const __scanFiles = lib.scanFiles;
	const __scanFilesList = lib.__scanFilesList;
	const __scanFileText = lib.__scanFileText;
	delete lib.__scanFilesList;
	delete lib.__scanFileText;

	function isThenable(v) {
		return v !== null && (typeof v === "object" || typeof v === "function") && typeof v.then === "function";
	}

	async function runBatchAsync(items, fn, results, startIdx, firstPromise, firstIdx, concurrency) {
		results[firstIdx] = await firstPromise;
		let next = startIdx;
		const workerCount = Math.min(concurrency, items.length - startIdx);
		if (workerCount <= 0) {
			return results;
		}
		const workers = [];
		for (let w = 0; w < workerCount; w++) {
			workers.push((async () => {
				while (next < items.length) {
					const idx = next;
					next = next + 1;
					results[idx] = await fn(items[idx], idx);
				}
			})());
		}
		await Promise.all(workers);
		return results;
	}

	lib.batch = function batch(items, fn, opts) {
		if (!Array.isArray(items)) {
			throw new TypeError("lib.batch(items, fn, opts?) requires an array");
		}
		if (typeof fn !== "function") {
			throw new TypeError("lib.batch(items, fn, opts?) requires a callback function");
		}
		let concurrency = 4;
		if (typeof opts === "number" && opts > 0) {
			concurrency = Math.floor(opts);
		} else if (opts && typeof opts === "object" && typeof opts.concurrency === "number" && opts.concurrency > 0) {
			concurrency = Math.floor(opts.concurrency);
		}
		if (concurrency < 1) {
			concurrency = 1;
		}
		const n = items.length;
		if (n === 0) {
			return [];
		}

		const results = new Array(n);
		for (let i = 0; i < n; i++) {
			const r = fn(items[i], i);
			if (isThenable(r)) {
				// Launch up to (concurrency - 1) additional in-flight workers alongside r.
				let next = i + 1;
				const extra = Math.min(concurrency - 1, n - next);
				if (extra <= 0) {
					return runBatchAsync(items, fn, results, next, r, i, concurrency);
				}
				const workers = [
					(async () => {
						results[i] = await r;
						while (next < n) {
							const idx = next;
							next = next + 1;
							results[idx] = await fn(items[idx], idx);
						}
					})()
				];
				for (let w = 0; w < extra; w++) {
					workers.push((async () => {
						while (next < n) {
							const idx = next;
							next = next + 1;
							results[idx] = await fn(items[idx], idx);
						}
					})());
				}
				return Promise.all(workers).then(() => results);
			}
			results[i] = r;
		}
		return results;
	};

	lib.sequence = async function sequence(items, fn) {
		if (!Array.isArray(items)) {
			throw new TypeError("lib.sequence(items, fn) requires an array");
		}
		if (typeof fn !== "function") {
			throw new TypeError("lib.sequence(items, fn) requires a callback function");
		}
		const out = [];
		for (let i = 0; i < items.length; i++) {
			out.push(await fn(items[i], i));
		}
		return out;
	};

	lib.parallel = function parallel(tasks) {
		if (!Array.isArray(tasks)) {
			throw new TypeError("lib.parallel(tasks) requires an array");
		}
		const promises = [];
		for (let i = 0; i < tasks.length; i++) {
			const t = tasks[i];
			promises.push(typeof t === "function" ? t() : t);
		}
		return Promise.all(promises);
	};

	lib.groupBy = function groupBy(items, fnOrKey) {
		if (typeof fnOrKey === "function") {
			if (!Array.isArray(items)) {
				throw new TypeError("lib.groupBy: items must be an array");
			}
			const out = {};
			for (let i = 0; i < items.length; i++) {
				const k = String(fnOrKey(items[i], i));
				if (!Object.hasOwn(out, k)) {
					out[k] = [];
				}
				out[k].push(items[i]);
			}
			return out;
		}
		return __groupByKey(items, fnOrKey);
	};

	lib.dedupe = function dedupe(items, fnOrKey) {
		if (typeof fnOrKey === "function") {
			if (!Array.isArray(items)) {
				throw new TypeError("lib.dedupe: items must be an array");
			}
			const seen = new Set();
			const out = [];
			for (let i = 0; i < items.length; i++) {
				const k = fnOrKey(items[i], i);
				if (!seen.has(k)) {
					seen.add(k);
					out.push(items[i]);
				}
			}
			return out;
		}
		return __dedupeKey(items, fnOrKey);
	};

	lib.scanFiles = function scanFiles(patternOrPaths, fnOrOpts, maybeOpts) {
		if (typeof fnOrOpts !== "function") {
			return __scanFiles(patternOrPaths, fnOrOpts);
		}
		const opts = (maybeOpts && typeof maybeOpts === "object") ? maybeOpts : {};
		const listed = __scanFilesList(patternOrPaths, opts);
		const paths = listed.paths;
		const maxBytes = listed.maxBytes;
		const results = [];
		let scanned = 0;
		for (let i = 0; i < paths.length; i++) {
			const file = paths[i];
			const src = __scanFileText(file, maxBytes);
			if (src === null) {
				continue;
			}
			scanned++;
			const val = fnOrOpts(src, file);
			if (val !== null && val !== undefined) {
				results.push(val);
			}
		}
		return {
			scanned: scanned,
			matched: results.length,
			truncated: listed.truncated,
			results: results
		};
	};
})();
`
