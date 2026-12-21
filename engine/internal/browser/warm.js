// Warm page, put in Odoo's module_set.hoot by patchWarm: when window.__WARDEN_WARM__ is set,
// runTests stops after the dry run and parks; window.__warden.run(ids) then runs the test files
// of the given test ids, the way runTests does, as many times as asked.
function wardenPark(suites, testModuleNames, fileSuffix) {
    const byPath = new Map(testModuleNames.map((name) => [getSuitePath(name), name]));
    const fileSuites = suites.filter((suite) => byPath.has(suite.fullName));
    const roots = suites.filter((suite) => !suite.parent);
    const walk = (job, fn) => (job.jobs ? job.jobs.forEach((j) => walk(j, fn)) : fn(job));
    // A minimized job loses its callbacks and current jobs: keep them to run the job again.
    Object.getPrototypeOf(roots[0]).minimize = function () {};
    let aTest;
    walk(roots[0], (t) => (aTest ||= t));
    Object.getPrototypeOf(aTest).minimize = function () {};
    // The hooks of each suite after the dry run, which a first run also has.
    const dryHooks = new Map();
    const eachSuite = (job, fn) => job.jobs && (fn(job), job.jobs.forEach((j) => eachSuite(j, fn)));
    const copyHooks = (hooks) => new Map([...hooks].map(([type, fns]) => [type, fns.slice()]));
    roots.forEach((root) => eachSuite(root, (s) => dryHooks.set(s, copyHooks(s.callbacks._callbacks))));
    let addonsKey = "";
    window.__warden = {
        runs: 0,
        busy: false,
        stopped: false,
        async run(ids) {
            this.runs++;
            this.busy = true;
            try {
                return await runIDs(ids);
            } finally {
                this.busy = false;
            }
        },
    };
    async function runIDs(ids) {
        // The page loads with manual=true: open the gate that its start waits for.
        const hoot = odoo.loader.modules.get("@web/../lib/hoot/hoot");
        let runner;
        try {
            runner = hoot.__debug__();
        } catch {
            runner = hoot.__debug__;
        }
        runner.manualStart();
        const want = new Set(ids);
        const select = (job) => {
            if (!job.jobs) {
                return want.has(job.id);
            }
            const kept = job.jobs.filter(select);
            job.setCurrentJobs(kept);
            return kept.length > 0;
        };
        roots.forEach(select);
        addonsKey = "";
        // A test ran when its last result is a new one: a stopped run leaves the rest as they were.
        const before = new Map();
        roots.forEach((root) => walk(root, (t) => want.has(t.id) && before.set(t, t.lastResults)));
        for (const fileSuite of fileSuites) {
            if (!fileSuite.currentJobs.length) {
                continue;
            }
            const moduleName = byPath.get(fileSuite.fullName);
            const moduleSet = await defineModuleSet(fileSuffix, [moduleName], new Set());
            const moduleSetLoader = new ModuleSetLoader(moduleSet);
            if (addonsKey !== moduleSet.addonsKey) {
                if (moduleSetLoader.modules.has(TEMPLATE_MODULE_NAME)) {
                    const templateModule = moduleSetLoader.modules.get(TEMPLATE_MODULE_NAME);
                    templateModule.setUrlFilters(moduleSet.filter ? [moduleSet.filter] : []);
                    templateModule.clearProcessedTemplates();
                }
                addonsKey = moduleSet.addonsKey;
            }
            const suite = describe(getSuitePath(moduleName), () => {
                moduleSetLoader.setup();
                moduleSetLoader.startModule(moduleName + fileSuffix);
            });
            const running = await start(suite);
            await moduleSetLoader.cleanup();
            disposeBootstrapInstances();
            if (!running) {
                // Stopped (fail fast): the runner is done for good, the page must load again.
                window.__warden.stopped = true;
                break;
            }
            walk(suite, (t) => (t.run = null));
            // Hooks registered by this run close over its module set: back to the dry run ones.
            eachSuite(suite, (s) => (s.callbacks._callbacks = copyHooks(dryHooks.get(s) || new Map())));
            // The run aborted the suites; listeners added with an aborted signal are never added.
            eachSuite(suite, (s) => (s._controller = null));
            suite.reset();
            await collectGarbageAndReport(suite.fullName, 0);
        }
        let ran = 0, failed = 0;
        for (const [test, last] of before) {
            if (test.lastResults && test.lastResults !== last) {
                ran++;
                failed += test.lastResults.pass ? 0 : 1;
            }
        }
        return { ran, failed };
    }
    return new Promise(() => {});
}
