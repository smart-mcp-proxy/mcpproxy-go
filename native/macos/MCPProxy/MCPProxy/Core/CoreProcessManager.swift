// CoreProcessManager.swift
// MCPProxy
//
// Manages the lifecycle of the mcpproxy core process: launching, monitoring,
// SSE event streaming, state refresh, and graceful shutdown.
//
// The manager is an actor to ensure all state mutations are serialized.

import Foundation

/// How often idle mode polls the socket for a core to attach to (GH #410).
/// Cheap: a file-exists check plus, only when that passes, one `/ready` call.
private let attachWatchInterval: TimeInterval = 2.0

// MARK: - Core Process Manager

/// Actor responsible for the full lifecycle of the mcpproxy core subprocess.
///
/// Lifecycle flow:
/// 1. Resolve the bundled binary (inside .app or on PATH)
/// 2. Launch the core process with `serve` arguments
/// 3. Poll the Unix socket until the core is ready
/// 4. Connect the APIClient and SSEClient
/// 5. Stream SSE events and periodically refresh state
/// 6. Handle process exit, errors, and reconnection
/// 7. Graceful shutdown with SIGTERM, escalating to SIGKILL
actor CoreProcessManager {

    // MARK: - Properties

    /// Exposed for synchronous termination in applicationWillTerminate.
    /// Safe to read from any isolation context since Process is thread-safe for terminate().
    nonisolated(unsafe) var managedProcess: Process?

    private var process: Process? {
        didSet { managedProcess = process }
    }
    private let appState: AppState
    /// Exposed for menu actions (enable/disable/restart/login servers).
    private(set) var apiClient: APIClient?

    /// Non-isolated accessor for menu action dispatch.
    nonisolated var apiClientForActions: APIClient? {
        // Safe because APIClient is an actor — all its methods are isolated
        get async { await apiClient }
    }
    private var sseClient: (any SSEStreaming)?
    private var sseTask: Task<Void, Never>?
    private var refreshTask: Task<Void, Never>?
    /// Poll for an external core while core autostart is off (GH #410).
    private var attachWatchTask: Task<Void, Never>?

    /// Set when this manager has been replaced by a newer one. A superseded
    /// manager must never publish to the shared AppState again: the app creates a
    /// FRESH CoreProcessManager on an explicit "Start MCPProxy Core", and the old
    /// one may still be inside its idle attach-watch. Without this, the old
    /// manager could observe the socket the NEW manager's core just created and
    /// mislabel that tray-spawned core as `.externalAttached` — after which the
    /// tray would refuse to stop it and leak it on quit.
    private var superseded: Bool = false

    /// True while an operation that establishes a connection to a core is
    /// running: an attach, or a reconnection.
    ///
    /// Every such operation SUSPENDS (probe, backoff sleep, connect, relaunch),
    /// and there are four things that can start one — the liveness tick, the SSE
    /// disconnect handler, the process-exit handler, and the attach watcher
    /// racing a manual retry. Without a gate, two can run at once: two
    /// `connectToCore()` calls replacing each other's clients and tasks, a late
    /// failure from one overwriting the other's `.connected` with `.error`, or —
    /// for a core we own — two `launchAndConnect()` calls that each spawn a core
    /// and orphan one holding the BBolt lock.
    ///
    /// Acquire it ONLY through `beginConnectionWork()`, which is synchronous and
    /// therefore atomic under actor isolation. A check followed by an `await`
    /// followed by a set guards nothing: another invocation runs during the
    /// suspension and passes the same check.
    private var connectionWorkInFlight: Bool = false
    /// Rungs of the relaunch ladder used so far. Readable for tests, which need
    /// to see that a successful relaunch clears it.
    private(set) var retryCount: Int = 0
    private let maxRetries: Int = 3
    private let notificationService: NotificationService
    private let reconnectionPolicy: ReconnectionPolicy

    /// Captured stderr output from the core process for error diagnostics.
    private var stderrBuffer: String = ""

    /// The resolved path to the mcpproxy binary.
    private var coreBinaryPath: String?

    /// API key generated for this session's core communication.
    /// API key for the current session. Exposed for Web UI URL construction.
    private(set) var sessionAPIKey: String?

    /// Non-isolated accessor for the API key (for menu actions).
    nonisolated var currentAPIKey: String? {
        get async { await sessionAPIKey }
    }

    /// Socket path for the core process.
    private let socketPath: String

    /// The bbolt database whose lock answers "is a core alive here?" when the
    /// socket has stopped answering (GH #933). Derived from `socketPath`.
    private let dataDirectoryLockPath: String

    /// How often the periodic refresh tick runs. Injectable so tests can drive
    /// the tick — and the liveness probe on it — without waiting 30 seconds.
    private let refreshInterval: TimeInterval

    /// Per-probe timeout. A liveness probe must fail fast: it runs on the
    /// refresh tick and everything behind it waits. The API client's own 30s
    /// request timeout is right for a real call and far too long here — it
    /// would let one slow sample stall the detector for a whole tick.
    ///
    /// 5s: three orders of magnitude above a healthy socket round-trip
    /// (sub-millisecond) and the same order as the core's own advertised SSE
    /// retry interval, so a core that is merely busy still gets to answer.
    private let probeTimeout: TimeInterval

    /// Consecutive missed readiness checks required before the tray concludes a
    /// still-listening core is lost.
    ///
    /// 2, not 1: readiness is a sample, and one miss is not evidence — a
    /// saturated core, a GC pause, or a laptop resuming from sleep can all eat
    /// one. It is not higher because each strike costs a full refresh interval,
    /// and 2 already bounds worst-case detection at ~1 minute for this case.
    /// The unambiguous case (socket gone) is not subject to the budget at all.
    private let probeFailureBudget: Int = 2

    /// Missed readiness checks since the last successful one. Reset on any
    /// success, so the budget counts CONSECUTIVE misses — otherwise a healthy
    /// core that blips once an hour would eventually be declared dead.
    private var consecutiveProbeFailures: Int = 0

    /// Short-timeout client used only for liveness probes.
    private var probeClient: APIClient?

    /// Set by `shutdown()` before it does anything else, and never cleared: a
    /// manager is single-use, like `superseded`.
    ///
    /// Setting `.idle` is not enough to stop work already in flight. A ladder
    /// sitting in its backoff sleep will wake up and launch a core after the
    /// user pressed Stop, leaving the tray showing "Stopped" while owning a
    /// running process — worse than showing an error, because nothing invites
    /// the user to look. Every step that can lead to a spawn checks this.
    private var shutdownRequested: Bool = false

    /// How many core processes this manager has actually started.
    ///
    /// The authoritative count for the invariant "never two cores on one data
    /// directory": it is incremented inside the one function that can create a
    /// process, so it cannot be fooled by a launched process that dies before it
    /// records itself. (An earlier version of these tests counted lines written
    /// by the launched script and reported ZERO while four cores were being
    /// spawned and reaped.)
    private(set) var coresLaunched: Int = 0

    /// Which launch a termination callback belongs to. A process we gave up on
    /// and reaped must not, when its callback finally lands, drive a relaunch.
    private var launchGeneration: Int = 0

    /// Fires when a core has been holding the socket without answering for too
    /// long, turning an indefinite wait into something the user can act on.
    private var unresponsiveDeadlineTask: Task<Void, Never>?

    /// What the socket probes of the CURRENT connection episode have shown.
    ///
    /// The wait path deliberately refuses to act on a single refused probe. That
    /// leaves one question open at the deadline: is this a live core we must keep
    /// our hands off, or a file a dead one left behind? Nobody else can answer
    /// it — the tray no longer unlinks anything, and the core's own
    /// `cleanupStaleSocket` (internal/server/listener_unix.go) does not run until
    /// a core is launched — so a stale file would deadlock startup forever.
    /// Accumulating the probes turns "one sample" into evidence.
    private var socketEvidence = SocketEvidence()

    /// Whether the wait we are currently in is allowed to end in a spawn. Carried
    /// from `start(maySpawn:)` so the escalation below cannot become a back door
    /// around the launch policy (#410) sixty seconds after it was applied.
    private var waitMaySpawn: Bool = false

    /// How long to wait for a core that holds the socket but will not answer
    /// before saying so. Matches `waitForSocket`'s 60s budget for a core we
    /// launched ourselves: a real core can be slow to start (Docker pulls, a
    /// large config) and this must not undercut that, but waiting forever is
    /// safe for the database and unusable for the person.
    private let unresponsiveCoreTimeout: TimeInterval

    /// How long a core we launched has to create its socket before the attempt
    /// is abandoned (and the process reaped). Injectable so a test can exercise
    /// the ladder without waiting a real minute per rung.
    private let socketWaitTimeout: TimeInterval

    // MARK: Stale-core supersede (Spec 092 FR-001/FR-002, issue #957)

    /// What the connected core last said about itself. Captured in
    /// `connectToCore()` — the one place a version report arrives — and read by
    /// the supersede evaluation that runs immediately after each connect.
    private var latestVersionReport: CoreVersionReport?

    /// "Which version would a restart get us?" Injectable so the state machine
    /// can be driven from a test without an app bundle or a subprocess.
    private let respawnVersionProvider: @Sendable () -> String?

    /// Resolved answer, memoised. The double optional distinguishes "not asked
    /// yet" from "asked, and there is no bundled core" — the provider shells
    /// out to the bundled binary, and re-running that on every reconnect would
    /// spawn a process per attempt.
    private var cachedRespawnVersion: String??

    /// Whether this manager has already acted on a stale core.
    ///
    /// FR-005 forbids restart loops, and one attempt is the honest budget: if
    /// the core that comes back still reports an old version, the assumption
    /// behind the whole mechanism ("the bundled binary is what starts") is
    /// wrong, and killing it again cannot discover that.
    private var supersedeAttempted: Bool = false

    // MARK: - Initialization

    /// - Parameters:
    ///   - socketPath: Path of the core's Unix socket. Defaults to
    ///     `~/.mcpproxy/mcpproxy.sock`. Injectable so a test (or a second app
    ///     instance) can be pointed at an isolated core instead of contending
    ///     with the user's live one — without it, nothing about attach mode is
    ///     testable, because attaching IS "probe this socket" (GH #926).
    ///   - refreshInterval: Period of the background refresh/liveness tick.
    ///   - probeTimeout: How long a single liveness probe may take before it
    ///     counts as a miss. See `probeTimeout` above.
    init(
        appState: AppState,
        notificationService: NotificationService,
        reconnectionPolicy: ReconnectionPolicy = .default,
        socketPath: String? = nil,
        refreshInterval: TimeInterval = 30.0,
        probeTimeout: TimeInterval = 5.0,
        unresponsiveCoreTimeout: TimeInterval = 60.0,
        socketWaitTimeout: TimeInterval = 60.0,
        respawnVersionProvider: @escaping @Sendable () -> String? = { BundledCore.respawnVersion() }
    ) {
        self.appState = appState
        self.notificationService = notificationService
        self.reconnectionPolicy = reconnectionPolicy
        self.refreshInterval = refreshInterval
        self.probeTimeout = probeTimeout
        self.unresponsiveCoreTimeout = unresponsiveCoreTimeout
        self.socketWaitTimeout = socketWaitTimeout
        self.respawnVersionProvider = respawnVersionProvider

        // `~/.mcpproxy/mcpproxy.sock`, or wherever this instance has been
        // relocated to (GH #936).
        let resolvedSocket = socketPath ?? InstancePaths.socketPath
        self.socketPath = resolvedSocket
        // The database of the core that owns THAT socket — see
        // `DataDirectoryLock.path(forSocket:)` for why it is derived from the
        // socket rather than from this instance's own root.
        self.dataDirectoryLockPath = DataDirectoryLock.path(forSocket: resolvedSocket)
    }

    // MARK: - Public API

    /// Start the core process and connect to it.
    ///
    /// Strategy: prefer a core that is ALREADY running — if the socket exists,
    /// probe it with a real API call and attach on success. Otherwise (a stale
    /// socket from a killed process fails that probe) launch our own.
    ///
    /// - Parameter maySpawn: whether the tray is permitted to launch a core
    ///   (GH #410). Attaching to a running core is never gated by this — only
    ///   spawning is. When spawning is refused and no core is running, the tray
    ///   goes idle and watches for one to appear, so a core the user starts
    ///   later (CLI, launchd, brew services) is picked up without a restart.
    func start(maySpawn: Bool = true) async {
        // The gate covers the WHOLE of start, spawn included. `retry()` kills the
        // managed process and then calls this; that process's termination
        // handler is on its way to starting a reconnection at the same time.
        // Without the gate around the spawn, both launch — two cores on one data
        // directory.
        guard !shutdownRequested else { return }
        guard beginConnectionWork() else {
            NSLog("[MCPProxy] start: another connection attempt is already running")
            return
        }
        defer { endConnectionWork() }

        // A fresh attempt reasons from fresh probes: whatever the socket did
        // during an earlier episode says nothing about this one.
        beginSocketEvidence()

        switch await attachIfCoreIsRunningLocked() {
        case .attached:
            return
        case .inFlight:
            // Cannot happen while we hold the gate, but treat it as "someone
            // else owns this" rather than as an invitation to spawn.
            return
        case .unusable(let reason):
            // A socket that has refused every probe beside a database nobody
            // holds is a dead core's leftovers, and the deadline below would
            // reach exactly that verdict, only 60 seconds later. bbolt takes
            // the lock before a core creates its listener, so a live core, even
            // a saturated one (GH #933), always holds it. `.unknown` proves
            // nothing and keeps the wait.
            if maySpawn, socketEvidence.onlyEverRefused,
               DataDirectoryLock.probe(path: dataDirectoryLockPath) == .free {
                NSLog("[MCPProxy] %@ refuses every probe and nobody holds %@ — "
                      + "a dead core's socket file; launching without waiting (%@)",
                      socketPath, dataDirectoryLockPath, reason)
                break
            }
            // Something is, or may be, on the other end of that socket. Do NOT
            // unlink it and do NOT start a competing core against the same data
            // directory. Wait instead — the attach watch re-probes and attaches
            // the moment it answers, and a deadline turns "waiting" into
            // something the user can act on if it never does.
            await waitForTheCoreThatIsAlreadyThere(reason: reason, maySpawn: maySpawn)
            return
        case .noCore:
            break
        }

        guard maySpawn else {
            await awaitExternalCore()
            return
        }

        // Nothing answered — but "nothing answered once" is not proof. Confirm
        // over a short window before doing anything destructive: a live core
        // will accept at least one connection, a stale socket file will refuse
        // every one.
        guard await confirmNothingIsListening() else {
            await waitForTheCoreThatIsAlreadyThere(
                reason: "something is listening on the socket", maySpawn: maySpawn
            )
            return
        }
        guard !shutdownRequested else { return }

        // Confirmed empty — and the tray does NOT unlink the socket file here.
        // A socket file left over from a dead core reaches this line only when
        // nobody holds its data directory (the `.unusable` case above); any
        // other file could be one that something bound AFTER the probes, and
        // unlinking that strands a live core.
        //
        // Cleaning up a genuinely stale file is the core's job anyway: it
        // removes one it can prove nobody is listening on (see
        // `cleanupStaleSocket` in internal/server/listener_unix.go) and refuses
        // to start when the socket really is in use.

        // Launch our own core as a subprocess
        await MainActor.run {
            appState.isStopped = false
            appState.ownership = .trayManaged
        }
        await launchWithRetries()
    }

    /// A core we cannot use is holding the socket. Wait for it rather than
    /// fighting it — but not forever (see `unresponsiveCoreTimeout`).
    ///
    /// - Parameter maySpawn: whether this wait is allowed to end in a launch if
    ///   the deadline expires having never seen anything accept a connection.
    private func waitForTheCoreThatIsAlreadyThere(reason: String, maySpawn: Bool) async {
        NSLog("[MCPProxy] Not taking over %@: %@ — waiting", socketPath, reason)
        waitMaySpawn = maySpawn
        await MainActor.run { appState.isStopped = false }
        await transitionState(to: .waitingForCore)
        startAttachWatch()
        armUnresponsiveCoreDeadline(reason: reason)
    }

    /// Retire this manager: stop watching and never touch AppState again. Called
    /// before the app swaps in a replacement manager.
    func supersede() {
        superseded = true
        cancelAttachWatch()
        cancelUnresponsiveCoreDeadline()
    }

    /// Whether `shutdown()` has been called. Read by background loops so they
    /// stop instead of waking up into a spawn.
    var isShuttingDown: Bool { shutdownRequested }

    // MARK: - Private: Connection-work gate

    /// Claim the right to establish a connection. Synchronous on purpose: under
    /// actor isolation a check-and-set with no `await` between them cannot be
    /// interleaved, which is exactly what makes this a guard rather than a hint.
    ///
    /// Internal rather than private only so tests can take the gate before
    /// calling `preflightLaunch()` — its first check is that the gate is held.
    func beginConnectionWork() -> Bool {
        guard !connectionWorkInFlight else { return false }
        connectionWorkInFlight = true
        return true
    }

    func endConnectionWork() {
        connectionWorkInFlight = false
    }

    // MARK: - Is a core alive at this socket, and how sure are we?

    /// One classification of the socket probe, shared by everything that asks.
    /// Startup and the attach watcher consult `assessCore()` itself; the
    /// liveness tick switches on `probeSocket()` directly because it counts
    /// strikes per case, but it applies the SAME mapping — absent = act now,
    /// localFailure = not evidence either way, refused = a strike, connectable =
    /// go ask `/ready`.
    ///
    /// That mapping used to differ between the two: the tick classified errno
    /// carefully while startup flattened everything that was not connectable
    /// into "no core", so a full listen backlog or `EMFILE` at startup still led
    /// to unlinking a live core's socket and spawning over it.
    enum CoreLiveness: Equatable {
        /// Socket connectable AND `/ready` answered. A core is definitely there.
        case alive
        /// Connectable, but no answer. Something IS listening — never take its
        /// socket.
        case listeningNoAnswer
        /// We cannot tell: refused connection (stale socket file OR a live core
        /// with a full listen queue) or a local failure (EMFILE/ENOMEM/EACCES).
        /// Never act destructively on this without confirmation over time.
        case indeterminate(String)
        /// No socket file at all. A running core always owns its socket file.
        case gone

        /// Whether it is categorically unsafe to take this socket over.
        var somethingIsListening: Bool {
            switch self {
            case .alive, .listeningNoAnswer: return true
            case .indeterminate, .gone: return false
            }
        }
    }

    /// Everything the probes have said about this socket since the current
    /// connection episode began. Deliberately conservative: it can only ever
    /// conclude "nothing has EVER been there", never "something is there".
    struct SocketEvidence: Equatable {
        /// Probes that found a socket file and were refused by it.
        private(set) var refusals: Int = 0

        /// Whether any probe got a connection accepted. One is enough, and it is
        /// never forgotten within the episode: a core that answered a minute ago
        /// and refuses now (a full listen backlog looks exactly like a stale
        /// file) is a core, and taking its socket is two writers on one database.
        private(set) var somethingAccepted: Bool = false

        mutating func record(_ probe: SocketTransport.SocketProbe) {
            switch probe {
            case .connectable:
                somethingAccepted = true
            case .refused:
                refusals += 1
            case .absent:
                // No file to be wrong about. Not evidence of a live core, and
                // not counted as a refusal either.
                break
            case .localFailure:
                // Descriptor exhaustion, ENOMEM, EACCES: our problem, not the
                // core's. It says nothing about the other end, so it can neither
                // prove staleness nor disprove it.
                break
            }
        }

        /// A socket FILE exists and not one connection has ever been accepted on
        /// it. Consistent with a dead core's leftovers — and equally consistent
        /// with a live core whose listen backlog was already full when the
        /// episode began, which is why this is never the whole answer.
        ///
        /// The data-directory lock is what separates the two (GH #933), and it
        /// is deliberately NOT folded in here: a lock is a fact about RIGHT NOW,
        /// not accumulated evidence. Latching it turned "a core is busy" into a
        /// verdict that outlived the core, so a saturated core that then died
        /// left the tray parked forever. See `reportUnresponsiveCore`, which
        /// asks the kernel afresh at every deadline.
        var onlyEverRefused: Bool { refusals > 0 && !somethingAccepted }
    }

    /// Fold one probe into the episode's evidence. Called from the two places
    /// that probe on behalf of a decision — the liveness assessment and the
    /// confirmation window — so the deadline reasons over every sample, not just
    /// the last one.
    private func record(probe: SocketTransport.SocketProbe) {
        socketEvidence.record(probe)
    }

    /// Forget what earlier episodes saw. A core that was alive before it died
    /// must not leave `somethingAccepted` behind to veto the recovery of the
    /// socket file it left on disk.
    private func beginSocketEvidence() {
        socketEvidence = SocketEvidence()
    }

    /// Probe the socket, then (only if something answered the connect) ask
    /// `/ready`. The single source of truth for core presence.
    private func assessCore() async -> CoreLiveness {
        let probe = SocketTransport.probeSocket(path: socketPath)
        record(probe: probe)
        switch probe {
        case .absent:
            return .gone
        case .localFailure(let code):
            return .indeterminate("liveness probe could not run (errno \(code))")
        case .refused:
            return .indeterminate("socket refused the connection")
        case .connectable:
            return await probeIsReady() ? .alive : .listeningNoAnswer
        }
    }

    /// Confirm over time that nothing is listening, before doing anything
    /// destructive (unlinking the socket, spawning a core).
    ///
    /// A single failed connect cannot distinguish a stale socket file from a
    /// live core whose listen queue is momentarily full — but a core that is
    /// really there will accept at least one connection across several attempts,
    /// and a stale file will refuse every one. This is the only honest way to
    /// turn `.indeterminate` into a decision, and being wrong here means two
    /// writers on one database.
    ///
    /// Internal rather than private so a test can start a listener between two
    /// of its probes and pin that it notices.
    ///
    /// - Parameter afterEachProbe: called with the index of each probe once its
    ///   result is in. The seam exists for the test of the race this function is
    ///   here to win: to exercise it the listener must bind strictly BETWEEN two
    ///   probes, and a test that starts a task and sleeps cannot establish that
    ///   ordering — if the task runs late its first probe already sees the
    ///   listener and the race is never run. Awaiting here lets a test hold the
    ///   confirmation at a known probe while it binds. Nil in production.
    func confirmNothingIsListening(
        attempts: Int = 3,
        interval: TimeInterval = 0.3,
        afterEachProbe: (@Sendable (Int) async -> Void)? = nil
    ) async -> Bool {
        for attempt in 0..<attempts {
            if attempt > 0 {
                do {
                    try await Task.sleep(nanoseconds: UInt64(interval * 1_000_000_000))
                } catch {
                    return false // cancelled — assume the worst and do nothing
                }
            }
            if shutdownRequested { return false }
            let probe = SocketTransport.probeSocket(path: socketPath)
            record(probe: probe)
            await afterEachProbe?(attempt)
            if probe == .connectable {
                NSLog("[MCPProxy] Something answered on %@ — not taking the socket over", socketPath)
                return false
            }
        }
        return true
    }

    /// What happened when we looked for a core to attach to.
    ///
    /// Three of these are emphatically NOT `noCore`, and conflating them is how
    /// a tray ends up destroying a running core:
    /// - `inFlight`: another task is already attaching. Spawning or going idle
    ///   would fight the attach under way.
    /// - `unusable`: something is, or may be, on the other end of that socket.
    ///   Never unlink it and never spawn against it — that is a second writer on
    ///   one BBolt database.
    enum AttachOutcome: Equatable {
        case attached
        case inFlight
        case unusable(reason: String)
        case noCore
    }

    /// Attach to a core that is already up, taking the connection gate.
    /// Used by the attach watcher, which is not already holding it.
    private func attachIfCoreIsRunningGated() async -> AttachOutcome {
        guard beginConnectionWork() else { return .inFlight }
        defer { endConnectionWork() }
        return await attachIfCoreIsRunningLocked()
    }

    /// Attach to a core that is already up. Caller MUST hold the connection gate.
    private func attachIfCoreIsRunningLocked() async -> AttachOutcome {
        guard !superseded, !shutdownRequested else { return .noCore }

        switch await assessCore() {
        case .alive:
            guard !superseded, !shutdownRequested else { return .noCore }
            await attachToExternalCore()
            return .attached
        case .listeningNoAnswer:
            return .unusable(reason: "a core is listening but did not answer")
        case .indeterminate(let why):
            // Cannot tell whether a core is there. The caller must not treat
            // this as an empty socket.
            return .unusable(reason: why)
        case .gone:
            return .noCore
        }
    }

    /// Idle mode (#410): no core, and we are not allowed to start one. Sit in the
    /// stopped state and poll for a core to attach to.
    private func awaitExternalCore() async {
        NSLog("[MCPProxy] Core autostart is off — idle, watching for an external core")
        await MainActor.run {
            appState.isStopped = true
            appState.coreState = .idle
        }
        startAttachWatch()
    }

    /// Poll the socket until a core shows up, then attach to it.
    private func startAttachWatch() {
        attachWatchTask?.cancel()
        attachWatchTask = Task { [weak self] in
            while !Task.isCancelled {
                try? await Task.sleep(nanoseconds: UInt64(attachWatchInterval * 1_000_000_000))
                guard !Task.isCancelled, let self else { return }
                guard await !self.isShuttingDown else { return }
                // Keep polling while another task is mid-attach: if that attach
                // fails, this watch is what picks the core up next time round.
                if case .attached = await self.attachIfCoreIsRunningGated() { return }
            }
        }
    }

    /// Stop watching for an external core (we are starting or shutting down).
    ///
    /// MUST only be called from OUTSIDE the watch task (shutdown, supersede,
    /// spawn). Calling it from within the attach path cancels the task that is
    /// performing the attach, so the connect it awaits fails with
    /// CancellationError — see attachToExternalCore, which drops the reference
    /// instead of cancelling.
    private func cancelAttachWatch() {
        attachWatchTask?.cancel()
        attachWatchTask = nil
    }

    /// How long a user-requested stop waits before SIGKILL: above the core's own
    /// 60s hard deadline, so that it only catches a wedged core. Same as the Go tray.
    private static let shutdownGrace: TimeInterval = 65.0

    /// Gracefully shut down the core process and all connections.
    ///
    /// A core we merely ATTACHED to is left running: we disconnect from it and
    /// stop there. That rule is now enforced by the ownership check below rather
    /// than by the fact that `process` happens to be nil for an attached core.
    func shutdown() async {
        // FIRST, before any suspension: stop work that is already in flight.
        // A ladder asleep in its backoff, an attach watch mid-probe, or a
        // reconnection waiting to retry will all otherwise wake up after this
        // returns and launch a core the user just asked us to stop — leaving the
        // tray showing "Stopped" while owning a running process. Never cleared:
        // a manager is single-use after shutdown.
        shutdownRequested = true

        await transitionState(to: .shuttingDown)
        cancelAttachWatch()
        cancelUnresponsiveCoreDeadline()

        // Disconnect SSE
        sseTask?.cancel()
        sseTask = nil
        refreshTask?.cancel()
        refreshTask = nil

        if let sseClient {
            await sseClient.disconnect()
        }
        sseClient = nil
        apiClient = nil
        probeClient = nil
        consecutiveProbeFailures = 0
        await MainActor.run {
            appState.apiClient = nil
            // An offer to restart a core we are no longer watching is worse
            // than no offer: clicking it would act on a pid nobody rechecked.
            appState.staleCorePrompt = nil
        }

        let ownsCore = await MainActor.run { appState.ownership.shouldTerminateOnShutdown }
        guard ownsCore else {
            NSLog("[MCPProxy] Disconnected from an externally-managed core — leaving it running")
            self.process = nil
            await transitionState(to: .idle)
            return
        }

        // Terminate the process if we own it. Exactly one signal: the core takes
        // a second one as "force quit" and skips its cleanup.
        await terminateManagedProcess(reason: "shutdown", grace: Self.shutdownGrace)

        // A launch may have been in flight when we set the flag: it checks the
        // flag before running the binary, but if it got past that check we sweep
        // it up here rather than leaving an orphan behind a "Stopped" icon.
        if let stray = self.process, stray.isRunning {
            await terminateManagedProcess(reason: "shutdown sweep")
        }

        // "Start" during the wait above put a new manager in charge of the
        // shared state: leave it alone.
        guard !superseded else { return }
        await transitionState(to: .idle)
    }

    /// Retry after an error.
    ///
    /// This must not become a back door around the launch policy (#410). If the
    /// core we lost was an EXTERNAL one and the user has core autostart off,
    /// retrying re-attaches or returns to idle — it does not silently spawn a
    /// tray-managed core the user asked us not to start. A core we own is
    /// relaunched as before.
    func retry() async {
        retryCount = 0
        stderrBuffer = ""

        // Clean up any existing process. Goes through the reaper so the exit
        // callback for the core WE just killed is recognised as belonging to an
        // abandoned launch — otherwise it lands as "the core crashed" and races
        // the start() below for the right to launch a replacement.
        await terminateManagedProcess(reason: "retry requested")

        let ownership = await MainActor.run { appState.ownership }
        let maySpawn = CoreLaunchPolicy.retryMaySpawn(
            ownership: ownership,
            policyAllowsSpawn: CoreLaunchPolicy().maySpawnCore
        )
        await start(maySpawn: maySpawn)
    }

    // MARK: - Private: Attach to External Core

    /// Attach to an already-running core process on the socket.
    private func attachToExternalCore() async {
        // Drop the watch WITHOUT cancelling it. This attach is usually running
        // INSIDE the watch task (that is how the core was noticed), so cancelling
        // here would cancel the very work we are about to await: connectToCore()
        // would throw CancellationError and the tray would sit in
        // "Failed to connect to external core: cancelled" while a perfectly
        // healthy core was running. The watch loop exits on its own the moment
        // attachIfCoreIsRunning() reports success.
        attachWatchTask = nil
        cancelUnresponsiveCoreDeadline()
        await MainActor.run {
            appState.ownership = .externalAttached
            // A core IS running, so we are not in the stopped state — even if we
            // were forbidden from starting one ourselves (#410 idle mode).
            appState.isStopped = false
        }
        await transitionState(to: .waitingForCore)

        do {
            try await connectToCore()
            await transitionState(to: .connected)
            await refreshStateOnConnect()
            startSSEStream()
            startPeriodicRefresh()
            // Spec 092 FR-001: the #957 case. The core we just attached to may
            // be an OLD one that an earlier tray started and nobody stopped.
            await evaluateSupersede()
        } catch {
            await transitionState(
                to: .error(.general("Failed to connect to external core: \(error.localizedDescription)"))
            )
        }
    }

    // MARK: - Private: Launch and Connect

    /// One launch attempt. THROWS on failure instead of publishing a terminal
    /// error, so a caller running the retry ladder can decide whether there is
    /// another rung. On success the ladder is cleared: a core that came back and
    /// is running normally must not carry old strikes into its next crash.
    private func launchAndConnectOnce() async throws {
        await transitionState(to: .launching)

        // Resolve the core binary
        let binaryPath = try resolveBinary()
        coreBinaryPath = binaryPath

        // Launch the process (core uses its own config API key)
        try await launchCore(binaryPath: binaryPath)

        // Wait for the socket to become available
        await transitionState(to: .waitingForCore)
        try await waitForSocket(timeout: socketWaitTimeout)

        // Connect API and SSE clients
        try await connectToCore()

        await transitionState(to: .connected)
        retryCount = 0
        await refreshStateOnConnect()
        startSSEStream()
        startPeriodicRefresh()
        // A launch can still land on a core we did not start: `waitForSocket`
        // is satisfied by whichever core owns the socket. And a spawn that
        // resolved to something other than the bundled binary reports an old
        // version too. Both are supersede cases, so the check runs here as well.
        await evaluateSupersede()
    }

    /// Terminate and REAP a process we launched, and return only once it is
    /// gone. Bumping the generation first means its termination callback — which
    /// lands asynchronously — is recognised as belonging to a launch we have
    /// already abandoned, so it cannot drive a relaunch.
    ///
    /// `process` is cleared before the wait, so a caller that finds none joins a
    /// stop that is still running: Quit during "Stop Core" must not terminate
    /// the app, and lose the SIGKILL below, while the core is still draining.
    private func terminateManagedProcess(reason: String, grace: TimeInterval = 5.0) async {
        guard let proc = process else {
            await runningStop?.value
            return
        }
        launchGeneration += 1
        process = nil

        guard proc.isRunning else { return }
        NSLog("[MCPProxy] Terminating PID %d (%@)", proc.processIdentifier, reason)
        AppLifecycle.shared.recordCoreTerminated(pid: proc.processIdentifier, reason: reason)
        kill(proc.processIdentifier, SIGTERM)

        let stop = Task {
            let deadline = Date().addingTimeInterval(grace)
            while proc.isRunning && Date() < deadline {
                try? await Task.sleep(nanoseconds: 100_000_000)
            }
            if proc.isRunning {
                NSLog("[MCPProxy] PID %d ignored SIGTERM — SIGKILL", proc.processIdentifier)
                kill(proc.processIdentifier, SIGKILL)
                proc.waitUntilExit()
            }
        }
        runningStop = stop
        await stop.value
    }

    /// The last stop `terminateManagedProcess` began. Awaiting a finished one
    /// returns at once.
    private var runningStop: Task<Void, Never>?

    /// Start the clock on a core that holds the socket but will not answer.
    ///
    /// Refusing to fight it is right for the database and, on its own, unusable
    /// for the person: `.waitingForCore` offers neither Stop nor Retry, so a
    /// permanently silent listener would leave quitting the app as the only
    /// move. The deadline turns it into an error the menu can act on — while the
    /// attach watch keeps running underneath, so a core that does eventually
    /// answer is still picked up without the user doing anything.
    private func armUnresponsiveCoreDeadline(reason: String) {
        unresponsiveDeadlineTask?.cancel()
        let timeout = unresponsiveCoreTimeout
        unresponsiveDeadlineTask = Task { [weak self] in
            try? await Task.sleep(nanoseconds: UInt64(timeout * 1_000_000_000))
            guard !Task.isCancelled, let self else { return }
            await self.reportUnresponsiveCore(reason: reason)
        }
    }

    private func cancelUnresponsiveCoreDeadline() {
        unresponsiveDeadlineTask?.cancel()
        unresponsiveDeadlineTask = nil
    }

    /// Still waiting when the deadline expired. Either a core really is there and
    /// silent — say so — or nothing ever was, and the wait is a deadlock we have
    /// to break ourselves.
    private func reportUnresponsiveCore(reason: String) async {
        guard !superseded, !shutdownRequested else { return }
        guard case .waitingForCore = await MainActor.run(body: { appState.coreState }) else { return }

        // This task IS the deadline; drop the handle before doing anything that
        // might cancel it, or we would cancel ourselves mid-launch.
        unresponsiveDeadlineTask = nil

        // Before concluding "stale", ask the one question the socket cannot
        // answer: is a live process holding this core's data directory RIGHT
        // NOW? A saturated core refuses every probe exactly as a dead core's
        // leftover file does, and only the lock tells them apart (GH #933).
        //
        // Asked fresh at every deadline, and never remembered between them.
        // "Something held it once" is not a reason to keep waiting: the kernel
        // drops `flock` the instant the holder dies, so a saturated core that
        // is subsequently SIGKILLed (jetsam, `kill -9`) leaves its socket file
        // behind and nothing else. A remembered verdict re-armed the deadline
        // on that dead core forever, and `.waitingForCore` offers neither Stop
        // nor Retry — quitting the app was the only way out.
        if socketEvidence.onlyEverRefused,
           case .heldByALiveProcess = DataDirectoryLock.probe(path: dataDirectoryLockPath) {
            // Keep waiting rather than launching or erroring: the attach watch
            // is still running underneath, so the core is picked up the moment
            // it drains its backlog — which is what the tray failed to do when
            // this was reproduced live, staying wedged on an error for 75
            // seconds while the core answered /ready normally.
            NSLog("[MCPProxy] %@ refuses every probe, but a live process holds %@ — "
                  + "a busy core, not a stale socket. Waiting again (%@)",
                  socketPath, dataDirectoryLockPath, reason)
            armUnresponsiveCoreDeadline(reason: reason)
            return
        }

        if socketEvidence.onlyEverRefused, await escalateToLaunchOverAStaleSocket(reason: reason) {
            return
        }

        NSLog("[MCPProxy] Giving up waiting for the core on %@ (%@)", socketPath, reason)
        await transitionState(to: .error(.general(
            "A core is holding \(socketPath) but is not responding (\(reason)). "
            + "Quit that process, then use Retry."
        )))
    }

    /// The deadline expired and not one connection has been accepted on this
    /// socket in the whole window: a file is on disk and the process that made it
    /// is gone. Launch a core rather than telling the user to quit a process that
    /// does not exist — the error we would otherwise show is unactionable, and
    /// Retry would repeat this same wait forever, because nothing else in the
    /// system removes that file. A refused socket beside a free data-directory
    /// lock never gets here: `start()` launches at once. This covers the rest —
    /// a lock held and then freed, or one that could not be read.
    ///
    /// Why this cannot resurrect the double-spawn hazard the tray-side unlink
    /// had. It never unlinks anything: the dangerous step is done by the core we
    /// spawn, which dials the socket immediately before removing it (a far
    /// tighter window than anything the tray can manage) and fails with "socket
    /// is in use by another process" when that dial succeeds — see
    /// `cleanupStaleSocket` in internal/server/listener_unix.go. Everything in
    /// front of that is unchanged: the connection gate is taken here, the
    /// confirmation window runs again as a last look, and the launch goes through
    /// `launchWithRetries` into the one choke point (`preflightLaunch`), behind
    /// which bbolt's exclusive lock on the data directory is the final backstop.
    /// And if a core has accepted so much as one connection during the window we
    /// are not here at all: `onlyEverRefused` is false, and stays false for the
    /// rest of the episode.
    ///
    /// Returns true when it has taken the episode over (nothing further to
    /// report), false when the caller should fall through to the error.
    private func escalateToLaunchOverAStaleSocket(reason: String) async -> Bool {
        guard waitMaySpawn else { return false }

        // The attach watch takes the gate for each of its probes and holds it for
        // microseconds. Wait for it rather than reporting an error we would have
        // to retract — but do not wait indefinitely, or a wedged connection
        // attempt would silence the deadline altogether.
        guard await claimConnectionWork(waitingUpTo: 1.0) else {
            NSLog("[MCPProxy] Deadline expired while a connection attempt is in flight — waiting again")
            armUnresponsiveCoreDeadline(reason: reason)
            return true
        }
        defer { endConnectionWork() }

        // A last look, with the gate held so no probe of ours is in flight: a
        // core that is merely slow accepts at least one of these, and that answer
        // ends the escalation. Same window the spawn path uses.
        guard await confirmNothingIsListening() else { return false }
        guard !superseded, !shutdownRequested else { return false }

        NSLog("[MCPProxy] Nothing has ever answered on %@ (%@) — treating it as a socket file "
              + "left behind by a dead core and launching", socketPath, reason)

        // Called from the deadline task, never from inside the watch itself, so
        // cancelling here cannot cancel an attach in progress.
        cancelAttachWatch()
        await MainActor.run {
            appState.isStopped = false
            appState.ownership = .trayManaged
        }
        await launchWithRetries()
        return true
    }

    /// Take the connection gate, waiting up to `seconds` for a short-lived holder
    /// to finish. Polls rather than queues: the gate is a flag, not a lock, and
    /// the only thing that ever holds it briefly is a probe.
    private func claimConnectionWork(waitingUpTo seconds: TimeInterval) async -> Bool {
        let deadline = Date().addingTimeInterval(seconds)
        while true {
            if beginConnectionWork() { return true }
            guard Date() < deadline, !shutdownRequested else { return false }
            do {
                try await Task.sleep(nanoseconds: 50_000_000)
            } catch {
                return false
            }
        }
    }

    /// Launch the core, climbing the retry ladder until it comes up or the
    /// rungs run out. Caller MUST hold the connection gate.
    ///
    /// The ladder lives with the gate holder, not in the process-termination
    /// callback. A core that dies during `launchAndConnectOnce()` fires that
    /// callback while this task still holds the gate, so the callback stands
    /// down — as it must, or it would launch a second core. If the ladder lived
    /// there, `maxRetries` would silently collapse to a single attempt.
    private func launchWithRetries() async {
        while true {
            guard !shutdownRequested else { return }

            // Never ladder INTO a socket somebody owns. A core that came up sick
            // — listening but not answering — makes connectToCore() fail, and
            // without this the reconnection path would happily relaunch on top
            // of it. The rung check is here as well as in launchCore() because
            // this one can do something useful about it: wait.
            if await assessCore().somethingIsListening {
                await waitForTheCoreThatIsAlreadyThere(
                    reason: "a core is already listening on the socket",
                    // We are inside the launch path, so spawning is permitted —
                    // but this wait can never escalate anyway: a probe just
                    // accepted, which is the one thing that rules it out.
                    maySpawn: true
                )
                return
            }

            do {
                try await launchAndConnectOnce()
                return // success; launchAndConnectOnce cleared the ladder
            } catch {
                let coreError = (error as? CoreError) ?? .general(error.localizedDescription)

                // A rung that gave up may have left a process RUNNING: a core
                // that hung without ever becoming ready is still a core. Reap it
                // before the next rung, or the ladder is a core factory.
                await terminateManagedProcess(reason: "launch attempt failed")

                guard !shutdownRequested else { return }
                guard coreError.isRetryable else {
                    // A config error or a port conflict will not fix itself.
                    await handleCoreError(coreError)
                    return
                }
                guard retryCount < maxRetries else {
                    await handleCoreError(.maxRetriesExceeded)
                    return
                }

                retryCount += 1
                NSLog("[MCPProxy] Core launch failed (%@) — retry %d/%d",
                      coreError.userMessage, retryCount, maxRetries)
                await transitionState(to: .reconnecting(attempt: retryCount))

                let delay = reconnectionPolicy.delay(forAttempt: retryCount)
                do {
                    try await Task.sleep(nanoseconds: UInt64(delay * 1_000_000_000))
                } catch {
                    return // cancelled
                }
            }
        }
    }

    // MARK: - Stale-core supersede (Spec 092 FR-001/FR-001a/FR-002, issue #957)

    /// Stage the version report `evaluateSupersede()` reasons over.
    ///
    /// The seam exists because the alternative — reaching the decision through
    /// a real connect — needs a core on a socket answering `/api/v1/info`, and
    /// the whole point of the state machine is the cases where that core is the
    /// WRONG version. Production sets this in `connectToCore()` only.
    func stageVersionReport(_ report: CoreVersionReport?) {
        latestVersionReport = report
    }

    /// Whether a supersede has already been attempted. Readable so a test can
    /// assert the idempotency budget was consumed (or not).
    var didAttemptSupersede: Bool { supersedeAttempted }

    /// The version a restart would bring, resolved once.
    private func respawnVersion() -> String? {
        if let cached = cachedRespawnVersion { return cached }
        let resolved = respawnVersionProvider()
        cachedRespawnVersion = .some(resolved)
        return resolved
    }

    /// Act on the core's version report: supersede it, offer to, or do nothing.
    ///
    /// Called after EVERY successful connect — attach, launch, reconnect — which
    /// is precisely "at attach time and whenever a version report arrives"
    /// (FR-001), because `/api/v1/info` is only read there.
    ///
    /// Caller MUST hold the connection gate: the automatic branches relaunch a
    /// core, and `launchWithRetries()` requires it.
    ///
    /// Internal rather than private so the state machine can be driven from a
    /// test that has already staged a report and a gate.
    func evaluateSupersede() async {
        guard !superseded, !shutdownRequested else { return }
        guard let report = latestVersionReport else { return }

        let bundled = respawnVersion()
        let ownership = await MainActor.run { appState.ownership }
        let decision = CoreSupersede.decide(
            report: report,
            respawnVersion: bundled,
            ownership: ownership,
            alreadyAttempted: supersedeAttempted
        )

        // Publish (or clear) the consent prompt before acting: an automatic
        // branch must not leave a stale offer in the menu, and a `.none`
        // verdict must retract one that no longer applies.
        let prompt = CoreSupersede.prompt(for: decision, report: report, respawnVersion: bundled)
        await MainActor.run { appState.staleCorePrompt = prompt }

        switch decision.action {
        case .none:
            NSLog("[MCPProxy] Supersede check: no action (%@)", decision.reason)

        case .askForConsent:
            NSLog("[MCPProxy] Supersede check: offering a restart (%@)", decision.reason)

        case .restartManaged:
            NSLog("[MCPProxy] Superseding stale core (%@)", decision.reason)
            supersedeAttempted = true
            await restartManagedCoreForSupersede()

        case .stopAndRespawn(let pid):
            NSLog("[MCPProxy] Superseding stale core PID %d (%@)", pid, decision.reason)
            supersedeAttempted = true
            await stopCoreByPIDAndRespawn(pid: pid)
        }
    }

    /// The user clicked the consent item (FR-002). Returns false when there is
    /// nothing to act on — no prompt, or a prompt with no pid — so the caller
    /// can present instructions instead of silently doing nothing.
    func supersedeWithConsent() async -> Bool {
        guard !superseded, !shutdownRequested else { return false }
        guard let prompt = await MainActor.run(body: { appState.staleCorePrompt }),
              let pid = prompt.pid else { return false }

        // Unlike the automatic branches, this one arrives from the menu without
        // the gate.
        guard beginConnectionWork() else {
            NSLog("[MCPProxy] Consent restart declined: a connection attempt is already running")
            return false
        }
        defer { endConnectionWork() }

        supersedeAttempted = true
        await MainActor.run { appState.staleCorePrompt = nil }
        await stopCoreByPIDAndRespawn(pid: pid)
        return true
    }

    /// A core we hold a Process handle for: the managed path is strictly better
    /// than a signal — it carries the launch generation, so the exit callback
    /// cannot be mistaken for a crash and drive a competing relaunch.
    private func restartManagedCoreForSupersede() async {
        await tearDownConnection()
        await terminateManagedProcess(reason: "superseding stale core")
        guard !superseded, !shutdownRequested else { return }
        await MainActor.run {
            appState.isStopped = false
            appState.ownership = .trayManaged
        }
        beginSocketEvidence()
        await launchWithRetries()
    }

    /// A core we only attached to. Signal it, wait for it to actually go, then
    /// take ownership and start the bundled one.
    private func stopCoreByPIDAndRespawn(pid: Int32) async {
        // Ask whether we CAN stop it before dropping a connection to a core
        // that — old as it is — is working. A pid we cannot identify (it died
        // and was recycled, or another user owns the process) means there is no
        // safe stop mechanism, which FR-002 answers with instructions, not with
        // an error and a severed connection.
        guard CoreProcessIdentity.isMCPProxyCore(pid: pid) else {
            NSLog("[MCPProxy] Cannot identify PID %d as an mcpproxy core — offering instructions", pid)
            await offerInstructionsInstead()
            return
        }

        await tearDownConnection()

        guard await stopCore(pid: pid) else {
            await transitionState(to: .error(.general(
                "Could not stop the old core (PID \(pid)). Quit it manually, then use Retry."
            )))
            return
        }
        guard !superseded, !shutdownRequested else { return }

        await MainActor.run {
            appState.isStopped = false
            appState.ownership = .trayManaged
            appState.staleCorePrompt = nil
        }
        beginSocketEvidence()
        await launchWithRetries()
    }

    /// Downgrade the offer to "here is how to do it yourself" (FR-002), keeping
    /// the connection to the old core intact. Silent when there is nothing left
    /// to describe.
    private func offerInstructionsInstead() async {
        guard let report = latestVersionReport, let bundled = respawnVersion() else { return }
        let prompt = StaleCorePrompt(
            runningVersion: report.runningVersion, bundledVersion: bundled, pid: nil
        )
        await MainActor.run { appState.staleCorePrompt = prompt }
    }

    /// SIGTERM, then SIGKILL, then confirm the socket is free.
    ///
    /// The identity check is re-run HERE rather than trusted from the
    /// `/api/v1/info` read: pids are recycled, and between the report and this
    /// signal the core may have died and had its number handed to something
    /// else. Signalling that would be an unbounded mistake.
    private func stopCore(pid: Int32) async -> Bool {
        guard CoreProcessIdentity.isMCPProxyCore(pid: pid) else {
            NSLog("[MCPProxy] Refusing to signal PID %d — it is not an mcpproxy process", pid)
            return false
        }

        NSLog("[MCPProxy] Stopping stale core PID %d (SIGTERM)", pid)
        AppLifecycle.shared.recordCoreTerminated(pid: pid, reason: "superseded by a newer tray")
        if kill(pid, SIGTERM) != 0 && errno != ESRCH {
            NSLog("[MCPProxy] SIGTERM to PID %d failed (errno %d)", pid, errno)
            return false
        }

        if await waitFor(seconds: 5.0, until: { !CoreProcessIdentity.isRunning(pid: pid) }) == false {
            // Five seconds have passed since the check above. A core that
            // exited during them can have had its pid recycled, and SIGKILL is
            // the one rung of this ladder the recipient cannot survive — so the
            // identity is proven again immediately before it, not inherited.
            guard CoreProcessIdentity.isMCPProxyCore(pid: pid) else {
                NSLog("[MCPProxy] PID %d is no longer an mcpproxy process — not sending SIGKILL", pid)
                return false
            }
            NSLog("[MCPProxy] PID %d ignored SIGTERM — SIGKILL", pid)
            _ = kill(pid, SIGKILL)
            guard await waitFor(seconds: 3.0, until: { !CoreProcessIdentity.isRunning(pid: pid) }) else {
                return false
            }
        }

        // The process is gone; the socket it owned may take a moment to stop
        // accepting. Launching before then trips `preflightLaunch`'s "a core is
        // already running" check and turns a successful supersede into an error.
        let socket = socketPath
        _ = await waitFor(seconds: 5.0, until: {
            SocketTransport.probeSocket(path: socket) != .connectable
        })
        return true
    }

    /// Poll `condition` until it holds or the budget runs out. Returns whether
    /// it held.
    private func waitFor(seconds: TimeInterval, until condition: @Sendable () -> Bool) async -> Bool {
        let deadline = Date().addingTimeInterval(seconds)
        while Date() < deadline {
            if condition() { return true }
            do {
                try await Task.sleep(nanoseconds: 100_000_000)
            } catch {
                return condition()
            }
        }
        return condition()
    }

    /// Drop everything bound to the core we are about to stop. Without this the
    /// SSE stream and the refresh tick keep running against a dying core and
    /// race the relaunch.
    private func tearDownConnection() async {
        sseTask?.cancel()
        sseTask = nil
        refreshTask?.cancel()
        refreshTask = nil
        if let sseClient {
            await sseClient.disconnect()
        }
        sseClient = nil
        apiClient = nil
        probeClient = nil
        consecutiveProbeFailures = 0
        await MainActor.run { appState.apiClient = nil }
    }

    // MARK: - Private: Error Handling

    /// Handle a core error by transitioning state and sending a notification.
    private func handleCoreError(_ error: CoreError) async {
        await transitionState(to: .error(error))
        await notificationService.sendCoreError(error: error)
    }

    // MARK: - Private: Binary Resolution

    /// Resolve the mcpproxy binary, checking multiple locations.
    private func resolveBinary() throws -> String {
        // 1. MCPPROXY_CORE_PATH environment override
        if let override = ProcessInfo.processInfo.environment["MCPPROXY_CORE_PATH"],
           !override.isEmpty {
            let fm = FileManager.default
            if fm.isExecutableFile(atPath: override) {
                return override
            }
            throw CoreError.general("MCPPROXY_CORE_PATH does not point to a valid binary: \(override)")
        }

        let fm = FileManager.default

        // 2. Bundled binary inside .app/Contents/Resources/bin/mcpproxy
        if let execPath = Bundle.main.executablePath {
            let execURL = URL(fileURLWithPath: execPath)
            let macOSDir = execURL.deletingLastPathComponent()
            let contentsDir = macOSDir.deletingLastPathComponent()
            if contentsDir.lastPathComponent == "Contents" {
                let bundled = contentsDir
                    .appendingPathComponent("Resources")
                    .appendingPathComponent("bin")
                    .appendingPathComponent("mcpproxy")
                if fm.isExecutableFile(atPath: bundled.path) {
                    return bundled.path
                }
            }
        }

        // 3. The LEGACY staged copy in Application Support, written by the old
        //    Go tray (`cmd/mcpproxy-tray`'s ensureManagedCoreBinary).
        //
        //    Spec 092 FR-030: it is checked AFTER the bundled core above, so it
        //    can never shadow it — this branch is reachable only for a build
        //    with no bundled core at all, where there is nothing to shadow. It
        //    stays in the list because that dev/legacy case still needs a core.
        //    The staleness of the file itself is handled separately, by
        //    `StagedCoreBinary.refreshIfStale()`; see that file's header for the
        //    full path analysis and for why it refreshes rather than deletes.
        let home = FileManager.default.homeDirectoryForCurrentUser.path
        let managedPath = "\(home)/Library/Application Support/mcpproxy/bin/mcpproxy"
        if fm.isExecutableFile(atPath: managedPath) {
            return managedPath
        }

        // 4. ~/.mcpproxy/bin/mcpproxy
        let dotPath = "\(home)/.mcpproxy/bin/mcpproxy"
        if fm.isExecutableFile(atPath: dotPath) {
            return dotPath
        }

        // 5. Common package manager locations
        let commonPaths = [
            "/opt/homebrew/bin/mcpproxy",
            "/usr/local/bin/mcpproxy",
        ]
        for path in commonPaths {
            if fm.isExecutableFile(atPath: path) {
                return path
            }
        }

        // 6. PATH lookup via `which`
        let whichProcess = Process()
        whichProcess.executableURL = URL(fileURLWithPath: "/usr/bin/which")
        whichProcess.arguments = ["mcpproxy"]
        let pipe = Pipe()
        whichProcess.standardOutput = pipe
        whichProcess.standardError = FileHandle.nullDevice
        try? whichProcess.run()
        whichProcess.waitUntilExit()
        if whichProcess.terminationStatus == 0 {
            let data = pipe.fileHandleForReading.readDataToEndOfFile()
            if let path = String(data: data, encoding: .utf8)?
                .trimmingCharacters(in: .whitespacesAndNewlines),
               fm.isExecutableFile(atPath: path) {
                return path
            }
        }

        throw CoreError.general("mcpproxy binary not found. Install via Homebrew or download from mcpproxy.app")
    }

    // MARK: - Private: Process Launch

    /// THE choke point's preflight. Every path that wants a core arrives at
    /// `launchCore` — start(), each rung of the ladder, retry(), the
    /// process-exit handler — so the invariant "never two cores on one data
    /// directory" is enforced HERE, once, instead of being a property of six
    /// call paths all staying disciplined. Three rounds of review have shown
    /// that discipline is not a thing to rely on.
    ///
    /// Every check is synchronous, so no other task on this actor can interleave
    /// between them and `proc.run()`. That is the whole of what actor isolation
    /// buys, and it is worth being honest about the rest: an EXTERNAL process
    /// can still bind the socket in the milliseconds after the last probe here.
    /// The backstops for that race are core-side, not tray-side — bbolt takes an
    /// exclusive lock on the data directory and the loser exits with code 3, and
    /// a core whose socket is already in use refuses to start at all.
    ///
    /// Throws rather than returning a Bool so the reason reaches the caller's
    /// error handling (and the user) unchanged.
    func preflightLaunch() throws {
        guard connectionWorkInFlight else {
            throw CoreError.general("internal error: tried to launch a core without the connection gate")
        }
        guard !shutdownRequested else {
            throw CoreError.general("shutting down")
        }
        if let existing = process, existing.isRunning {
            throw CoreError.general(
                "internal error: tried to launch a core while PID \(existing.processIdentifier) is still running"
            )
        }
        if SocketTransport.probeSocket(path: socketPath) == .connectable {
            throw CoreError.general("A core is already running on \(socketPath)")
        }
    }

    /// Launch the mcpproxy core process.
    private func launchCore(binaryPath: String) async throws {
        try preflightLaunch()

        let proc = Process()
        proc.executableURL = URL(fileURLWithPath: binaryPath)
        // `["serve"]` unless this instance has been relocated, in which case the
        // core is told the same root the tray resolved — a core writing the real
        // ~/.mcpproxy while the tray watches a scratch socket is the accident
        // GH #936 is about.
        proc.arguments = InstancePaths.coreArguments

        // Let core use its own config API key (or auto-generate one).
        // We fetch the key from core via socket after it starts.
        var env = ProcessInfo.processInfo.environment
        env.removeValue(forKey: "MCPPROXY_API_KEY")
        // Enable socket communication
        env["MCPPROXY_SOCKET"] = "true"
        // Tray-launched core is allowed to write to macOS Keychain — user
        // explicitly opened the GUI app, so OS prompts are expected.
        // See issue #409 / internal/secret/keyring_provider.go.
        env["MCPPROXY_KEYRING_WRITE"] = "1"
        // Tell the core it was launched by the tray, so telemetry's launch_source
        // can say so. Without this a tray-spawned core is unclassifiable: its
        // parent is this app (not launchd, so not login_item) and it has no TTY
        // (so not cli), leaving launch_source "unknown".
        //
        // The PKG installer launches this app with MCPPROXY_LAUNCHED_BY=installer
        // (scripts/postinstall.sh); that first-run attribution outranks
        // "tray", so do not overwrite it.
        if env["MCPPROXY_LAUNCHED_BY"] != "installer" {
            env["MCPPROXY_LAUNCHED_BY"] = "tray"
        }
        proc.environment = env

        // Capture stderr for error diagnostics
        let stderrPipe = Pipe()
        proc.standardError = stderrPipe
        proc.standardOutput = FileHandle.nullDevice

        // Monitor stderr in the background
        stderrBuffer = ""
        let stderrHandle = stderrPipe.fileHandleForReading
        Task { [weak self] in
            for try await line in stderrHandle.bytes.lines {
                await self?.appendStderr(line)
            }
        }

        // Set up process group for clean termination
        proc.qualityOfService = .userInitiated

        // Handle unexpected termination. The generation stamps WHICH launch this
        // callback belongs to: a process we gave up on and reaped must not, when
        // its callback finally lands, drive a fresh relaunch.
        launchGeneration += 1
        let generation = launchGeneration
        proc.terminationHandler = { [weak self] terminatedProcess in
            let status = terminatedProcess.terminationStatus
            let pid = terminatedProcess.processIdentifier
            Task {
                await self?.handleProcessExit(status: status, generation: generation, pid: pid)
            }
        }

        do {
            try proc.run()
        } catch {
            throw CoreError.general("Failed to launch core: \(error.localizedDescription)")
        }

        coresLaunched += 1
        process = proc
        // On the record before anything can go wrong with it: "which tray
        // started this core, and when" is the first question a dropped MCP
        // session raises (#862).
        AppLifecycle.shared.recordCoreLaunched(
            pid: proc.processIdentifier,
            reason: "tray launched core (\(binaryPath))"
        )
    }

    /// Append a line to the stderr buffer (called from background task).
    private func appendStderr(_ line: String) {
        // Keep the last 100 lines for diagnostics
        let lines = stderrBuffer.components(separatedBy: "\n")
        if lines.count > 100 {
            stderrBuffer = lines.suffix(100).joined(separator: "\n")
        }
        stderrBuffer += line + "\n"
    }

    // MARK: - Private: Socket Wait

    /// Poll the Unix socket until it becomes available or the timeout expires.
    private func waitForSocket(timeout: TimeInterval) async throws {
        let deadline = Date().addingTimeInterval(timeout)
        let pollInterval: UInt64 = 250_000_000 // 250ms

        while Date() < deadline {
            // Check if the process has already exited
            if let process, !process.isRunning {
                let code = process.terminationStatus
                let stderr = stderrBuffer
                throw CoreError.fromExitCode(code, stderr: stderr)
            }

            if SocketTransport.isSocketAvailable(path: socketPath) {
                return
            }

            try await Task.sleep(nanoseconds: pollInterval)
        }

        throw CoreError.startupTimeout
    }

    // MARK: - Private: Connect to Core

    /// Create API and SSE clients connected to the core via the Unix socket.
    private func connectToCore() async throws {
        // First connect via socket (no API key needed — socket is trusted)
        NSLog("[MCPProxy] connectToCore: creating APIClient via socket=%@", socketPath)

        let client = APIClient(
            socketPath: socketPath,
            baseURL: "http://127.0.0.1:8080",
            apiKey: nil
        )

        // Verify the core is ready
        NSLog("[MCPProxy] connectToCore: calling /ready...")
        let ready = try await client.ready()
        guard ready else {
            throw CoreError.general("Core reported not ready")
        }
        NSLog("[MCPProxy] connectToCore: core is ready")

        // Fetch version info and extract API key from web_ui_url
        NSLog("[MCPProxy] connectToCore: calling /api/v1/info...")
        let info = try await client.info()
        NSLog("[MCPProxy] connectToCore: got version=%@", info.version)

        // Spec 092 FR-001a: the version report the supersede check reasons over.
        // Recorded, not acted on — acting here would restart a core from inside
        // the function every connect path awaits. `evaluateSupersede()` runs at
        // the end of those paths instead.
        latestVersionReport = CoreVersionReport(
            runningVersion: info.version,
            launchedBy: info.launchedBy ?? "",
            pid: info.pid
        )

        // Extract API key from web_ui_url (e.g. "http://127.0.0.1:8080/ui/?apikey=abc123")
        if let urlComponents = URLComponents(string: info.webUiUrl),
           let apikeyItem = urlComponents.queryItems?.first(where: { $0.name == "apikey" }),
           let key = apikeyItem.value, !key.isEmpty {
            sessionAPIKey = key
            NSLog("[MCPProxy] connectToCore: extracted API key from core (prefix=%@...)", String(key.prefix(8)))
        } else {
            NSLog("[MCPProxy] connectToCore: WARNING - no API key found in web_ui_url: %@", info.webUiUrl)
        }

        // Extract the base URL (scheme + host + port) from the web_ui_url
        // so the tray can open the Web UI on the correct port.
        let webUIBase: String
        if let comps = URLComponents(string: info.webUiUrl),
           let scheme = comps.scheme, let host = comps.host {
            let port = comps.port.map { ":\($0)" } ?? ""
            webUIBase = "\(scheme)://\(host)\(port)"
        } else {
            webUIBase = "http://127.0.0.1:8080"
        }

        await MainActor.run {
            // Spec 092 FR-015: the explicit policy contract. Assigned on every
            // connect (including reconnects), which is how a config hot-reload
            // on the core side reaches the tray.
            //
            // A pre-092 core reports no `update_policy`; that is a different
            // fact from "no core has answered yet", and only this line can tell
            // them apart. Stamping the legacy default here is what keeps those
            // cores on their old behaviour while the tray stays quiet until it
            // has actually heard from one.
            //
            // BEFORE `version`, and that order is load-bearing: @Published
            // fires its subscribers synchronously from willSet, and the launch
            // update check hangs off `$version`. Assigning version first ran
            // that check under whatever policy preceded this response.
            appState.coreUpdatePolicy = info.updatePolicy ?? .legacyDefault
            appState.version = info.version
            appState.webUIBaseURL = webUIBase
            if let update = info.update, update.available, let latest = update.latestVersion {
                appState.updateAvailable = latest.hasPrefix("v") ? String(latest.dropFirst()) : latest
                // Spec 079 FR-002. Cleared as well as set: a core that stops
                // reporting a delta (checker restarted, went offline) must not
                // leave a stale age on screen next to a fresh version.
                appState.updateBehindSummary = update.behindSummary
            }
        }

        apiClient = client
        // Separate client for liveness probes: same socket, much shorter
        // timeout, and never shared with the UI so a probe can never be queued
        // behind a slow user-facing request.
        consecutiveProbeFailures = 0
        await MainActor.run { appState.apiClient = client }

        // Create SSE client — uses TCP (not socket) so needs the API key
        NSLog("[MCPProxy] connectToCore: creating SSEClient (TCP, apiKey=%@, base=%@)",
              sessionAPIKey != nil ? "set" : "nil", webUIBase)
        sseClient = SSEClient(
            baseURL: webUIBase,
            apiKey: sessionAPIKey
        )
        NSLog("[MCPProxy] connectToCore: done")
    }

    // MARK: - Private: SSE Streaming

    /// Install the stream source. Production sets this in `connectToCore`; the
    /// only other caller is the test that drives `startSSEStream` end to end,
    /// which is what pins the generation capture to the real wiring rather than
    /// to `SSEStreamSession` alone.
    func installSSEClient(_ client: any SSEStreaming) {
        sseClient = client
    }

    /// Start consuming the SSE event stream.
    ///
    /// Internal rather than private so that test can exist. Everything it does
    /// is one call to `SSEStreamSession`; the reason that matters is in the
    /// comment inside.
    func startSSEStream() {
        guard let sseClient else { return }

        sseTask?.cancel()
        sseTask = Task { [weak self] in
            // The generation is captured where the STREAM opens, not where an
            // event arrives — a stream belongs to exactly one connection, and an
            // arrival-time read after a reconnect returns the new generation and
            // passes the guard it was meant to fail. That rule lives in
            // SSEStreamSession so it is testable; keep this body a single call.
            await SSEStreamSession.run(
                captureGeneration: { await self?.currentConnectionGeneration() },
                open: { await sseClient.connect() },
                handle: { event, generation in
                    await self?.handleSSEEvent(event, generation: generation)
                }
            )
            // Stream ended -- trigger reconnection if still connected
            guard !Task.isCancelled else { return }
            await self?.handleSSEDisconnect()
        }
    }

    /// Handle a single SSE event.
    ///
    /// IMPORTANT: SSE `status` events fire frequently (every few seconds).
    /// We must NOT re-fetch the full server list on each one — that would
    /// trigger @Published updates which cause MenuBarExtra to duplicate items.
    /// Instead, only update lightweight counters from the inline status data.
    /// The generation of the connection the tray is on right now.
    private func currentConnectionGeneration() async -> Int {
        await MainActor.run { appState.connectionGeneration }
    }

    /// - Parameter generation: the connection whose stream delivered this event,
    ///   captured when that stream was opened. Glance publishes are rejected if
    ///   the tray has since reconnected.
    /// Internal, not private, so the glance routing test can drive the real
    /// dispatch: an adapter for an event name this switch never routes is dead
    /// code, and nothing else in the app would notice.
    func handleSSEEvent(_ event: SSEEvent, generation: Int) async {
        switch event.event {
        case "status":
            // Status events contain inline stats. Spec 048: any change that
            // would also flip connected_count emits a `servers.changed`
            // event (delivered within ~50 ms by spec 047's coalescer) which
            // already updates the per-server appState. Stat aggregates are
            // updated unconditionally from the inline payload — no refetch.
            if let data = event.data.data(using: .utf8),
               let json = try? JSONSerialization.jsonObject(with: data) as? [String: Any],
               let stats = json["upstream_stats"] as? [String: Any] {
                let total = stats["total_servers"] as? Int ?? 0
                let tools = stats["total_tools"] as? Int ?? 0
                await MainActor.run {
                    if appState.totalServers != total { appState.totalServers = total }
                    if appState.totalTools != tools { appState.totalTools = tools }
                }
            }

        case "servers.changed":
            // Spec 047: prefer the embedded server list in the event payload
            // and skip the GET /api/v1/servers refetch entirely. Falls back to
            // refetch when running against an older core that publishes
            // notify-only events (no `servers` field).
            let oldQuarantined = await MainActor.run { appState.quarantinedToolsCount }
            var consumedFromPayload = false
            if let data = event.data.data(using: .utf8),
               let envelope = try? JSONDecoder().decode(ServersChangedEnvelope.self, from: data),
               let servers = envelope.payload.servers {
                await appState.updateServers(servers)
                consumedFromPayload = true
            }
            if !consumedFromPayload {
                await refreshServers()
            }
            await MainActor.run { appState.serversVersion += 1 }
            let newQuarantined = await MainActor.run { appState.quarantinedToolsCount }
            // Notify on new quarantine events
            if newQuarantined > oldQuarantined {
                await notificationService.sendQuarantineAlert(
                    server: "upstream",
                    toolCount: newQuarantined
                )
            }

        case "attention.changed":
            // Spec 109 FR-001/FR-006: the wire payload is narrowed to
            // `{count, ids}` per subscriber — refetch the full item shape
            // (summaries, fixes) rather than reconstructing it from ids.
            await refreshAttention()

        case "review.changed":
            // The payload is a notification only; ReviewQueueView refetches the
            // authoritative one-row-per-server queue when it is visible.
            await refreshReviewQueue()
            let change = ReviewChange.decode(event.data)
            await MainActor.run { NotificationCenter.default.post(name: .reviewChanged, object: change) }

        case "security.scan_settled":
            // Scan completion is separate from review changes: a clean scan
            // can capture definitions without changing approval status.
            guard let data = event.data.data(using: .utf8),
                  let raw = try? JSONSerialization.jsonObject(with: data) as? [String: Any] else { return }
            let payload = raw["payload"] as? [String: Any] ?? raw
            guard let serverName = payload["server_name"] as? String else { return }
            await MainActor.run { NotificationCenter.default.post(name: .scanSettled, object: serverName) }

        case "config.reloaded":
            // Configuration reloaded; refresh everything once.
            // A re-init loop re-emits config.reloaded each cycle even when the
            // SSE connection stays up, so treat it as an instability signal:
            // this re-arms the settle gate and suppresses the replay-driven
            // quarantine/sensitive notifications for the duration (MCP-2328).
            await notificationService.markConnectionUnsettled()
            await refreshState()
            await MainActor.run {
                appState.serversVersion += 1
                appState.activityVersion += 1
            }

        case GlanceEvent.upstreamCompleted, GlanceEvent.internalCompleted, GlanceEvent.policyDecision:
            // Tray Glance: adapt the payload into a row and prepend it.
            // `activity.policy_decision` is here because a blocked call emits
            // nothing else — it never dispatches, so no completion event
            // follows — and a block is the one outcome that must not wait 30
            // seconds for the poll to reveal it.
            // Deliberately NO refreshActivity() here — a REST GET per event is
            // network amplification, not push. The 30s reconciling poll
            // (refreshGlanceActivity) replaces these optimistic rows with the
            // storage-assigned records. `activity.tool_call.started` is ignored:
            // the core does not persist started events, so a row built from one
            // would never be reconciled. `activityVersion` is deliberately NOT
            // bumped either — ActivityView reloads on that counter
            // (ActivityView.swift → loadSummary + loadActivities), so a
            // per-event bump is the same amplification through a second door
            // whenever the Activity window is open.
            guard let data = event.data.data(using: .utf8),
                  let entry = GlanceEvent.adapt(eventName: event.event, data: data) else {
                break
            }
            await appState.prependGlanceActivity(entry, generation: generation)

        case "profiles.changed":
            // Spec 108-f: a profile was created, edited, renamed or deleted (by
            // any surface). Refetch the list; bursts coalesce (250 ms).
            scheduleProfilesRefresh()

        case "client.binding_changed":
            // Spec 108-f: a client's binding, credential or lock changed.
            scheduleClientsRefresh()

        case "oauth.authorization_pending":
            // Spec 132: an MCP client asked to sign in. The tray lists it and
            // notifies once; approval happens on the Web UI page.
            guard let pending = SignInWire.decodePending(event.data) else { break }
            switch SignInPresentation.action(for: pending) {
            case .notifyRemote(let text):
                // Spec 145: a remote request is not in /oauth/authorizations and
                // is approved by typing the code shown in the requesting browser.
                let current = await MainActor.run { appState.isCurrentConnection(generation) }
                if current {
                    await notificationService.sendRemoteSignInRequest(requestId: pending.requestID, text: text)
                }
            case .listAndNotify(let label):
                let isNew = await MainActor.run {
                    // An event of an earlier stream belongs to a core we left.
                    appState.isCurrentConnection(generation)
                        && appState.addSignInRequest(id: pending.requestID, rawLabel: pending.clientLabel)
                }
                if isNew {
                    await notificationService.sendSignInRequest(requestId: pending.requestID, clientLabel: label)
                }
            }

        case "oauth.authorization_decided":
            guard let decided = SignInWire.decodeDecided(event.data) else { break }
            await MainActor.run {
                if appState.isCurrentConnection(generation) { appState.removeSignInRequest(id: decided.requestID) }
            }

        case "ping":
            // Keepalive; no action needed
            break

        default:
            break
        }
    }

    /// Handle SSE disconnect by attempting reconnection.
    private func handleSSEDisconnect() async {
        guard case .connected = await MainActor.run(body: { appState.coreState }) else { return }

        // Check if the socket is still alive
        if SocketTransport.isSocketAvailable(path: socketPath) {
            // Socket is fine; just reconnect SSE
            startSSEStream()
        } else {
            // Socket gone; core likely crashed
            await handleCoreLoss()
        }
    }

    // MARK: - Private: State Refresh

    /// Start a periodic refresh task that polls the core every `refreshInterval`.
    ///
    /// The tick is also the tray's liveness detector for a core it does not own
    /// (GH #926). See `coreIsAlive()`.
    private func startPeriodicRefresh() {
        refreshTask?.cancel()
        let interval = refreshInterval
        refreshTask = Task { [weak self] in
            while !Task.isCancelled {
                try? await Task.sleep(nanoseconds: UInt64(interval * 1_000_000_000))
                guard !Task.isCancelled, let self else { break }
                // Stop refreshing the moment the core is gone: handleCoreLoss()
                // takes over (and restarts this task if it reconnects).
                guard await self.coreIsAlive() else { break }
                await self.refreshState()
            }
        }
    }

    /// Liveness probe for the periodic tick — the ONLY thing that notices a
    /// dead core we did not spawn (GH #926).
    ///
    /// A core the tray launched is watched by `Process.terminationHandler`. An
    /// ATTACHED core has no Process and no PID, and the other two candidate
    /// detectors are inert: `SSEClient` retries forever without ever finishing
    /// its stream (so `handleSSEDisconnect()` never runs), and every refresh
    /// helper swallows its errors by design. The result was a tray that showed
    /// a healthy icon indefinitely after the core died.
    ///
    /// The probe is the same one `attachIfCoreIsRunning()` uses to decide a core
    /// is there in the first place — socket, then a real API call — so "we think
    /// we are connected" is checked against exactly the evidence that made us
    /// connect. Returns true when the core answered (or when we are not in a
    /// state where the question applies); returns false after handing off to
    /// reconnection.
    func coreIsAlive() async -> Bool {
        // Only meaningful while we believe we are connected. Any other state is
        // already being driven by launch/reconnect/shutdown logic.
        guard case .connected = await MainActor.run(body: { appState.coreState }) else { return true }

        switch SocketTransport.probeSocket(path: socketPath) {
        case .absent:
            // No socket FILE. A running core always owns its socket file, so
            // this one is unambiguous — act on it immediately. This is the
            // reporter's case (`kill -9` plus a cleaned-up socket).
            NSLog("[MCPProxy] Core socket %@ is gone — reconnecting", socketPath)
            consecutiveProbeFailures = 0
            await handleCoreLoss()
            return false

        case .localFailure(let code):
            // Descriptor exhaustion, out of memory, permissions. Our problem,
            // not the core's — it is not evidence either way, so it must not
            // even count as a strike.
            NSLog("[MCPProxy] Liveness probe could not run (errno %d) — not treating as core loss", code)
            return true

        case .refused:
            // AMBIGUOUS: a dead process leaves a stale socket file that refuses
            // connections, and so does a live core whose listen backlog is
            // momentarily full. Same evidence, opposite conclusions — so it gets
            // the same tolerance as a missed readiness check rather than an
            // immediate verdict.
            return await recordProbeFailure(reason: "socket refused connections")

        case .connectable:
            // Something is listening. Whether it is HEALTHY is a softer
            // question: a saturated core can miss a readiness check and be
            // perfectly fine a second later. Condemning it on one sample would
            // put "reconnecting" in the menu bar every time the core got busy.
            if await probeIsReady() {
                consecutiveProbeFailures = 0
                return true
            }
            return await recordProbeFailure(reason: "no answer from /ready")
        }
    }

    /// Count one inconclusive probe. Returns true while the budget holds (treat
    /// the core as alive), false once it is spent — having handed off to
    /// reconnection.
    private func recordProbeFailure(reason: String) async -> Bool {
        consecutiveProbeFailures += 1
        guard consecutiveProbeFailures >= probeFailureBudget else {
            NSLog("[MCPProxy] Core liveness check missed (%d/%d): %@",
                  consecutiveProbeFailures, probeFailureBudget, reason)
            return true
        }

        NSLog("[MCPProxy] Core failed %d consecutive liveness checks (%@) — reconnecting",
              consecutiveProbeFailures, reason)
        consecutiveProbeFailures = 0
        await handleCoreLoss()
        return false
    }

    /// One readiness call, bounded by `probeTimeout` rather than the API
    /// client's generous request timeout.
    private func probeIsReady() async -> Bool {
        // ONE probe client for the manager's whole life: the same socket and the
        // same short timeout are wanted before the attach (is a core there?) and
        // after it (is it still there?). Creating one per probe would also mint a
        // routing token per probe, and the attach watcher probes every 2s.
        let client: APIClient
        if let existing = probeClient {
            client = existing
        } else {
            client = APIClient(socketPath: socketPath, requestTimeout: probeTimeout)
            probeClient = client
        }
        return (try? await client.ready()) == true
    }

    /// The core we were connected to is gone. Reuse the reconnection path, which
    /// re-attaches to a core that comes back and refuses to spawn a replacement
    /// for one we never owned.
    func handleCoreLoss() async {
        // Read state first (this suspends), THEN claim the gate — the claim must
        // be the last thing before the work, with no suspension between claim
        // and use.
        guard case .connected = await MainActor.run(body: { appState.coreState }) else { return }
        guard beginConnectionWork() else { return }
        defer { endConnectionWork() }

        await transitionState(to: .reconnecting(attempt: 1))
        await attemptReconnection()
    }

    /// `refreshState()` for a fresh connection (attach, launch, reconnect).
    /// The server list is SSE-driven (Spec 048), so a core that is already
    /// settled never sends the `servers.changed` that would fill it; fetch it
    /// once here so Home, Servers and the Profile editor are not empty until the
    /// five-minute safety net runs (Spec 108-k live QA).
    private func refreshStateOnConnect() async {
        await refreshState()
        await refreshServers()
    }

    /// Fetch full state from the core and update appState.
    /// Spec 048: dropped the per-tick refreshServers() call. The server list
    /// is now SSE-driven (spec 047 servers.changed payload). MCPProxyApp
    /// installs a separate 5-min safety-net timer for missed-event recovery.
    private func refreshState() async {
        await refreshActivity()
        await refreshSessions()
        await refreshGlanceActivity()
        await refreshGlanceSessions()
        await refreshUsage()
        await refreshTokenMetrics()
        await refreshSecurityStatus()
        await refreshProfiles()
        await refreshClients()
        await refreshAttention()
        await refreshReviewQueue()
        await refreshSignInRequests()
        // Bump activityVersion so ActivityView reloads. Still needed after the
        // glance's SSE work: the bus emits `activity.tool_call.completed` and
        // `activity.internal_tool_call.completed` (internal/runtime/events.go),
        // which feed the glance rows only — there is no bare "activity" event,
        // and nothing else republishes the full log ActivityView renders.
        await MainActor.run { appState.activityVersion += 1 }
    }

    /// Fetch Docker and quarantine status from the API.
    private func refreshSecurityStatus() async {
        guard let apiClient else { return }
        do {
            let dockerOK = try await apiClient.dockerStatus()
            if !dockerOK {
                // The Docker health checker can get stuck at "max retries exceeded"
                // even when Docker is running fine. Check the config as a fallback:
                // if docker_isolation.enabled is true in the running config, treat as available.
                let configEnabled = await MainActor.run { appState.totalServers > 0 }
                if configEnabled {
                    // Servers are connected — Docker must be working if isolation is enabled.
                    // Spec 048: appState.servers is SSE-fed, so read it directly instead
                    // of issuing another GET /api/v1/servers on every periodic refresh.
                    let hasStdioServers = await MainActor.run {
                        appState.servers.contains(where: { $0.connected && $0.protocol == "stdio" })
                    }
                    await MainActor.run {
                        appState.dockerAvailable = hasStdioServers || dockerOK
                    }
                } else {
                    await MainActor.run {
                        if appState.dockerAvailable != dockerOK { appState.dockerAvailable = dockerOK }
                    }
                }
            } else {
                await MainActor.run {
                    if appState.dockerAvailable != dockerOK { appState.dockerAvailable = dockerOK }
                }
            }
        } catch {
            // Non-fatal
        }
        do {
            let diag = try await apiClient.diagnostics()
            await MainActor.run {
                if let q = diag.quarantineEnabled {
                    if appState.quarantineEnabled != q { appState.quarantineEnabled = q }
                }
            }
        } catch {
            // Non-fatal
        }
    }

    /// Fetch the server list and update appState.
    private func refreshServers() async {
        guard let apiClient else { return }
        do {
            let servers = try await apiClient.servers()
            await appState.updateServers(servers)
        } catch {
            // Non-fatal; we'll retry on the next refresh
        }
    }

    /// Fetch the needs-attention list from `GET /api/v1/attention` and update
    /// appState (Spec 109 FR-001). Driven on connect, on the periodic
    /// refresh, and on `attention.changed` SSE events.
    func refreshAttention() async {
        guard let apiClient else { return }
        let (generation, sequence) = await MainActor.run {
            (appState.connectionGeneration, appState.nextAttentionRequest())
        }
        do {
            let response = try await apiClient.attention()
            await MainActor.run {
                appState.updateAttention(response.items, connectionGeneration: generation,
                                         requestSequence: sequence)
            }
        } catch {
            // Non-fatal; we'll retry on the next refresh or SSE event.
        }
    }

    /// Reload the pending browser sign-in requests (Spec 132): on connect and
    /// reconnect, so a request made while the tray was not listening still
    /// shows, and on the periodic tick, which also drops expired ones. A core
    /// with the feature off (404) leaves nothing listed.
    /// Test seam: replaces the GET (nil = use `apiClient`).
    private var signInRequestsFetcher: (@Sendable () async throws -> [SignInWire.Summary]?)?

    func setSignInRequestsFetcher(_ fetcher: (@Sendable () async throws -> [SignInWire.Summary]?)?) {
        signInRequestsFetcher = fetcher
    }

    func refreshSignInRequests() async {
        // An SSE event that lands while the GET is in flight, or a reconnect,
        // makes the answer stale (see `AppState.applySignInReload`): fetch again.
        for _ in 0..<3 {
            let ticket = await MainActor.run { appState.signInReloadTicket() }
            let fetched: [SignInWire.Summary]?
            do {
                if let fetcher = signInRequestsFetcher {
                    fetched = try await fetcher()
                } else if let apiClient {
                    fetched = try await apiClient.signInRequests()
                } else {
                    return
                }
            } catch {
                // Non-fatal; keep what is listed but drop what has expired.
                await MainActor.run { appState.expireSignInRequests() }
                return
            }
            let result = await MainActor.run { appState.applySignInReload(fetched, ticket: ticket) }
            if result == .applied { return }
        }
    }

    func refreshReviewQueue() async {
        guard let apiClient else { return }
        let count = (try? await apiClient.reviewQueue().count) ?? 0
        await MainActor.run { appState.reviewQueueCount = count }
    }

    /// Spec 048: long-cadence safety-net wrapper around `refreshServers`.
    /// Called by a 5-minute Combine timer in `MCPProxyApp` to guard against
    /// missed `servers.changed` SSE events. Separate name documents intent —
    /// this is *not* the on-demand refresh path (that's been retired).
    func refreshServersForSafetyNet() async {
        await refreshServers()
    }

    /// Debounce window for the `profiles.changed` / `client.binding_changed`
    /// refetches: a bulk move or an admin-key upgrade emits one event per client.
    static let profileRefreshDebounce: UInt64 = 250_000_000

    private var profilesRefreshTask: Task<Void, Never>?
    private var clientsRefreshTask: Task<Void, Never>?

    func scheduleProfilesRefresh() {
        profilesRefreshTask?.cancel()
        profilesRefreshTask = Task { [weak self] in
            try? await Task.sleep(nanoseconds: Self.profileRefreshDebounce)
            guard !Task.isCancelled else { return }
            await self?.refreshProfiles()
            // A rename or delete also moves bindings; the rows follow.
            await self?.refreshClients()
        }
    }

    func scheduleClientsRefresh() {
        clientsRefreshTask?.cancel()
        clientsRefreshTask = Task { [weak self] in
            try? await Task.sleep(nanoseconds: Self.profileRefreshDebounce)
            guard !Task.isCancelled else { return }
            await self?.refreshClients()
        }
    }

    /// Fetch the profile list (Spec 108-k) and update appState. Driven on
    /// connect, on the periodic refresh and on `profiles.changed`, so an edit
    /// made in the Web UI, the CLI or by an agent reaches every native picker.
    func refreshProfiles() async {
        guard let apiClient else { return }
        let generation = await MainActor.run { appState.connectionGeneration }
        do {
            let list = try await apiClient.profilesV3()
            await MainActor.run {
                guard appState.isCurrentConnection(generation) else { return }
                if appState.profiles != list.profiles { appState.profiles = list.profiles }
                let anonymous = list.anonymousProfile ?? ""
                if appState.anonymousProfile != anonymous { appState.anonymousProfile = anonymous }
            }
        } catch {
            // Non-fatal; we'll retry on the next refresh or SSE event.
        }
    }

    /// Fetch the client rows with their bindings and warnings (Spec 108-k).
    func refreshClients() async {
        guard let apiClient else { return }
        let generation = await MainActor.run { appState.connectionGeneration }
        do {
            let response = try await apiClient.clientsV3()
            await MainActor.run {
                guard appState.isCurrentConnection(generation) else { return }
                if appState.clients != response.clients { appState.clients = response.clients }
                let warnings = response.warnings ?? []
                if appState.clientWarnings != warnings { appState.clientWarnings = warnings }
            }
        } catch {
            // Non-fatal (a server-edition core has no /clients); retry later.
        }
    }

    /// Fetch recent activity and update appState.
    private func refreshActivity() async {
        guard let apiClient else { return }
        do {
            let activity = try await apiClient.recentActivity(limit: 10)
            await appState.updateActivity(activity)
        } catch {
            // Non-fatal; we'll retry on the next refresh
        }
    }

    /// Fetch recent MCP sessions and update appState.
    private func refreshSessions() async {
        guard let apiClient else { return }
        do {
            let sessions = try await apiClient.sessions(limit: 5)
            await MainActor.run { appState.recentSessions = sessions }
        } catch {
            // Non-fatal; we'll retry on the next refresh
        }
    }

    /// Tray Glance: fetch the type-filtered tool-call feed for the menu's
    /// "Recent" rows. Separate from `refreshActivity()` on purpose — that feed
    /// stays broad because the native Dashboard renders the full activity log.
    ///
    /// The body lives on `AppState` behind `GlanceDataSource`, like the other
    /// two glance fetches: a catch block reachable only from here is a catch
    /// block no test can see, which is how this one came to swallow its errors.
    private func refreshGlanceActivity() async {
        guard let apiClient else { return }
        await appState.refreshGlanceActivity(from: apiClient)
    }

    /// Tray Glance: fetch active-only sessions for the menu's "Clients" rows.
    /// Separate from `refreshSessions()`, which must keep closed sessions so
    /// ActivityView can resolve session ids to client names.
    private func refreshGlanceSessions() async {
        guard let apiClient else { return }
        await appState.refreshGlanceSessions(from: apiClient)
    }

    /// Tray Glance: fetch the 24h usage aggregate that backs both the header
    /// count and the histogram submenu.
    /// Non-fatal, and retried on the next refresh — but a failure is RECORDED
    /// rather than swallowed. Silently keeping the loading state would tell the
    /// user a fetch that is never coming back is still in flight; `refreshUsage`
    /// publishes the failure so the submenu can say so.
    private func refreshUsage() async {
        guard let apiClient else { return }
        await appState.refreshUsage(from: apiClient)
    }

    /// Fetch token metrics and feature flags from the status endpoint and update appState.
    private func refreshTokenMetrics() async {
        guard let apiClient else { return }
        // Before the read: a mode read from the previous core must not reach the next.
        let generation = await MainActor.run { appState.connectionGeneration }
        do {
            let status = try await apiClient.status()
            if let metrics = status.upstreamStats?.tokenMetrics {
                await MainActor.run { appState.tokenMetrics = metrics }
            }
            // Spec 109-k FR-080a: rides the same periodic status read, so the
            // scope filters appear without a restart once the core lists them.
            let available = status.scopeFiltersAvailable
            await MainActor.run {
                if appState.scopeFiltersAvailable != available {
                    appState.scopeFiltersAvailable = available
                }
            }
            await refreshAutoRouting(servedMode: status.routingMode, generation: generation)
            // Spec 149: one notification on the first start after the policy
            // migration. The revision is remembered, so a dismissed-later or
            // still-open notice never notifies twice.
            if let notice = status.policy?.migrationNotice {
                let key = "policyMigrationNotified.\(notice.revision)"
                if !UserDefaults.standard.bool(forKey: key) {
                    UserDefaults.standard.set(true, forKey: key)
                    await notificationService.sendPolicyMigrationNotice(revision: notice.revision)
                }
            }
        } catch {
            // Non-fatal; token metrics are optional
        }
    }

    /// Spec 104: the decision behind `routing_mode: "auto"`, for the tray menu.
    /// Read only while the core serves auto; a failed read keeps the last one.
    private func refreshAutoRouting(servedMode: String?, generation: Int) async {
        guard let apiClient else { return }
        var shown: AutoRoutingPresentation?
        if servedMode == "auto" {
            guard let routing = try? await apiClient.routing() else { return }
            shown = AutoRoutingPresentation(routing.autoRouting)
        }
        await MainActor.run { [shown] in
            guard appState.isCurrentConnection(generation) else { return }
            if appState.autoRouting != shown { appState.autoRouting = shown }
        }
    }

    // MARK: - Private: Process Exit Handling

    /// Handle the core process exiting.
    func handleProcessExit(status: Int32, generation: Int? = nil, pid: Int32? = nil) async {
        // A callback from a launch we already abandoned says nothing about the
        // core we have now. Acting on it is how a reaped attempt turns into an
        // extra spawn.
        if let generation, generation != launchGeneration {
            NSLog("[MCPProxy] Ignoring exit of superseded launch %d (current %d)",
                  generation, launchGeneration)
            return
        }

        let stderr = stderrBuffer
        let exitedPID = pid ?? process?.processIdentifier ?? 0

        // Recorded whatever we decide to do about it, and recorded here rather
        // than only in the retry branches: an exit that leads to no retry (the
        // user stopped it, a clean shutdown) is exactly the one that otherwise
        // leaves no trace at all (#862).
        AppLifecycle.shared.recordCoreExited(
            pid: exitedPID,
            status: status,
            reason: "core process exited"
        )

        // An expected exit — the user stopped the core, the manager is shutting
        // it down, the app is terminating, or Sparkle stopped THIS pid for a
        // pre-install swap — is neither surfaced as an error nor retried. The
        // app-termination path (`applicationWillTerminate`) terminates the core
        // directly while the tray is still `.connected`, so it sets
        // `appState.isTerminating`; a clean (status 0) exit with none of these
        // intents is an EXTERNAL kill and DOES trigger recovery below.
        //
        // Read the intents in ONE MainActor hop so they are a consistent
        // snapshot, then revalidate the launch generation: this hop is a
        // suspension point and actor reentrancy could let a retry advance the
        // generation while we were away, in which case this callback is stale
        // and must not notify or start recovery against the replacement. The
        // pre-update intent is matched by pid, so a stale intent for a different
        // (already-replaced) core can never mark this exit expected.
        let intent = await MainActor.run {
            (stopped: appState.isStopped,
             shuttingDown: { if case .shuttingDown = appState.coreState { return true }; return false }(),
             terminating: appState.isTerminating,
             stoppingForUpdate: appState.stoppedForUpdatePID != nil && appState.stoppedForUpdatePID == exitedPID)
        }
        if let generation, generation != launchGeneration {
            NSLog("[MCPProxy] handleProcessExit: launch %d superseded by %d during exit handling, standing down",
                  generation, launchGeneration)
            return
        }
        if CoreError.isExpectedExit(
            userStopped: intent.stopped, shuttingDown: intent.shuttingDown,
            appTerminating: intent.terminating, stoppingForUpdate: intent.stoppingForUpdate
        ) {
            NSLog("[MCPProxy] handleProcessExit: expected exit (status %d), not retrying", status)
            return
        }

        let error = CoreError.fromExitCode(status, stderr: stderr)

        // Send notification for non-trivial errors
        await notificationService.sendCoreError(error: error)

        // sendCoreError is another suspension point: a competing retry, a
        // shutdown, or a replacement launch may have advanced the generation
        // while it was in flight. Revalidate before touching shared recovery
        // state — the non-retryable branch writes `.error`, which would
        // otherwise clobber the state of the launch that superseded us.
        if let generation, generation != launchGeneration {
            NSLog("[MCPProxy] handleProcessExit: superseded during notification, not recovering")
            return
        }

        if error.isRetryable && retryCount < maxRetries {
            // Honour the same gate as every other reconnection entry point. If
            // one is already running it is ALREADY relaunching this core, and it
            // owns the whole retry ladder — standing down here loses nothing.
            guard beginConnectionWork() else {
                NSLog("[MCPProxy] handleProcessExit: a reconnection is already in flight")
                return
            }
            defer { endConnectionWork() }
            await transitionState(to: .reconnecting(attempt: retryCount + 1))
            await attemptReconnection()
        } else {
            await transitionState(to: .error(error))
        }
    }

    // MARK: - Private: Reconnection

    /// Attempt to reconnect after a failure.
    /// Run the retry ladder to completion. Caller MUST hold the connection gate.
    ///
    /// The ladder lives HERE, in the task that holds the gate, rather than in
    /// the process-termination callback. It used to depend on each relaunched
    /// core's exit callback starting the next attempt — but that callback now
    /// (correctly) stands down when a reconnection is already running, which
    /// silently reduced `maxRetries` to a single relaunch for a core that
    /// crashes instantly. Owning the loop here keeps both properties: exactly
    /// one launch at a time, AND every rung of the ladder.
    private func attemptReconnection() async {
        // The core we were connected to answered plenty of probes; none of that
        // is evidence about the socket we are about to reason over now.
        beginSocketEvidence()
        while true {
            guard !shutdownRequested else { return }
            let delay = reconnectionPolicy.delay(forAttempt: max(retryCount, 1))
            do {
                try await Task.sleep(nanoseconds: UInt64(delay * 1_000_000_000))
            } catch {
                return // Cancelled
            }
            guard !shutdownRequested else { return }

            // If a core is up on the socket — ours or someone else's — attach to
            // it rather than starting another.
            if SocketTransport.isSocketAvailable(path: socketPath) {
                do {
                    try await connectToCore()
                    await transitionState(to: .connected)
                    retryCount = 0
                    await refreshStateOnConnect()
                    startSSEStream()
                    startPeriodicRefresh()
                    // A reconnect can land on a DIFFERENT core than the one we
                    // lost (the socket is whoever owns it now), so the version
                    // report is fresh evidence and gets the same check.
                    await evaluateSupersede()
                    return
                } catch {
                    // Fall through to relaunch
                }
            }

            let ownership = await MainActor.run { appState.ownership }
            guard ownership == .trayManaged else {
                // External core is gone and we don't own it. Say so — and keep
                // watching the socket, so a core that comes back (launchd, brew
                // services, the user re-running `mcpproxy serve`) is picked up
                // without needing a menu click. Same cheap poll idle mode uses.
                await transitionState(
                    to: .error(.general("External core process is no longer available"))
                )
                startAttachWatch()
                return
            }

            await launchWithRetries()
            return
        }
    }

    // MARK: - Private: State Transition

    /// Transition the core state via the main actor.
    private func transitionState(to newState: CoreState) async {
        await appState.transition(to: newState)

        // Signal connection instability so replay-driven notifications
        // (quarantine, sensitive-data) are suppressed until the connection
        // settles. Every reconnect / relaunch / crash funnels through here,
        // so during a backend re-init loop the gate is re-armed each cycle and
        // never settles — breaking the notification storm (MCP-2328).
        // `.connected` is the steady state and is intentionally NOT marked.
        switch newState {
        case .launching, .waitingForCore, .reconnecting, .error:
            await notificationService.markConnectionUnsettled()
        case .idle, .connected, .shuttingDown:
            break
        }
    }

    // MARK: - Private: API Key Generation

    /// Generate a cryptographically secure random API key (32 bytes, hex-encoded).
    private func generateAPIKey() -> String {
        var bytes = [UInt8](repeating: 0, count: 32)
        _ = SecRandomCopyBytes(kSecRandomDefault, bytes.count, &bytes)
        return bytes.map { String(format: "%02x", $0) }.joined()
    }
}


struct ReviewChange: Decodable, Sendable {
    let server: String?
    let servers: [String]?
    let skills: Bool?

    static func decode(_ data: String) -> ReviewChange? {
        struct Envelope: Decodable { let payload: ReviewChange }
        let bytes = Data(data.utf8)
        let decoder = JSONDecoder()
        return (try? decoder.decode(Envelope.self, from: bytes).payload)
            ?? (try? decoder.decode(ReviewChange.self, from: bytes))
    }

    func affectsTools(on name: String) -> Bool {
        guard skills != true else { return false }
        if let servers { return servers.contains(name) }
        return server == nil || server == "" || server == name
    }
}
