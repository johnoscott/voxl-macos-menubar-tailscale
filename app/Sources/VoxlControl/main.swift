import AppKit
import Combine
import SwiftUI

@MainActor
final class AppDelegate: NSObject, NSApplicationDelegate, NSMenuDelegate {
    let model = Model()
    var item: NSStatusItem!
    var window: NSWindow?
    var subs = Set<AnyCancellable>()

    func applicationDidFinishLaunching(_ n: Notification) {
        if let i = CommandLine.arguments.firstIndex(of: "--snapshot"), i + 1 < CommandLine.arguments.count {
            Task { await snapshot(CommandLine.arguments[i + 1]) }
            return
        }
        item = NSStatusBar.system.statusItem(withLength: NSStatusItem.squareLength)
        let menu = NSMenu()
        menu.delegate = self
        menu.autoenablesItems = false
        item.menu = menu
        model.$state.removeDuplicates().sink { [weak self] s in self?.updateIcon(s) }.store(in: &subs)
        model.listen()
        Connections.shared.model = model
        Task {
            await Connections.shared.refreshPeers()
            // voxl-control --open voxl-m1b [--open …] [--overview]: opens connections at launch (tabs of one window).
            let args = CommandLine.arguments
            for (i, a) in args.enumerated() where a == "--open" && i + 1 < args.count {
                for _ in 0..<20 where model.state == nil { try? await Task.sleep(nanoseconds: 250_000_000) } // our own node name
                if let u = voxlURL(args[i + 1], ownNode: Connections.shared.ownNode) { Connections.shared.open(u) }
            }
            if args.contains("--overview") { Connections.shared.showOverview() }
        }
    }

    // Main menu actions while windows are open (the app is then a regular app).
    @objc func showSettings(_ sender: Any?) { openSettings() }
    @objc func newConnectionWindow(_ sender: Any?) { Connections.shared.askAndOpen(asTab: false) }
    @objc func showOverview(_ sender: Any?) { Connections.shared.showOverview() }
    @objc func newWindowForTab(_ sender: Any?) { Connections.shared.askAndOpen(asTab: true) } // ⌘T with no viewer in front

    func applicationShouldHandleReopen(_ a: NSApplication, hasVisibleWindows: Bool) -> Bool {
        openSettings()
        return false
    }

    func updateIcon(_ s: VoxlState?) {
        let (symbol, label): (String, String)
        switch (s?.voxl, s?.viewers ?? 0) {
        case (nil, _): (symbol, label) = ("exclamationmark.triangle", "voxl-tsnet is not running")
        case ("running", let v) where v > 0: (symbol, label) = ("eye.fill", v == 1 ? "voxl: 1 viewer" : "voxl: \(v) viewers")
        case ("running", _): (symbol, label) = ("play.display", "voxl is on")
        case ("failing", _): (symbol, label) = ("exclamationmark.triangle", "voxl is not starting")
        case ("starting", _): (symbol, label) = ("hourglass", "voxl is starting")
        default: (symbol, label) = ("display", "voxl is off")
        }
        let img = NSImage(systemSymbolName: symbol, accessibilityDescription: label) ?? NSImage(systemSymbolName: "display", accessibilityDescription: label)
        img?.isTemplate = true
        item.button?.image = img
        item.button?.toolTip = label
        item.button?.appearsDisabled = s?.voxl == "stopped"
    }

    func menuNeedsUpdate(_ menu: NSMenu) {
        menu.removeAllItems()
        func add(_ title: String, _ enabled: Bool = true, _ run: (() -> Void)? = nil) {
            let i = NSMenuItem(title: title, action: run == nil ? nil : #selector(fire(_:)), keyEquivalent: "")
            i.target = self
            i.representedObject = run
            i.isEnabled = enabled && run != nil
            menu.addItem(i)
        }
        guard let s = model.state else {
            add("The voxl-tsnet service is not running")
            menu.addItem(.separator())
            add("Open Log") { Files.openLog(Files.tsnetLog) }
            add("Quit Voxl Control") { NSApp.terminate(nil) }
            return
        }
        let on = s.voxl == "running"
        add(["running": s.viewers == 0 ? "voxl is on" : s.viewers == 1 ? "voxl is on, 1 viewer" : "voxl is on, \(s.viewers) viewers",
             "starting": "voxl is starting", "failing": "voxl is not starting"][s.voxl] ?? "voxl is off")
        if !s.canStart { add("Set a password in Settings first") }
        if !s.last_error.isEmpty && s.voxl == "failing" { add(String(s.last_error.prefix(70))) }
        menu.addItem(.separator())
        if s.voxl == "stopped" || s.voxl == "failing" { add("Start", s.canStart) { self.act("/start") } }
        if s.voxl != "stopped" {
            add("Stop") { if self.okToStop(s) { self.act("/stop") } }
            add(s.restart_needed ? "Restart to Apply Changes" : "Restart", on) { Task { await restart(self.model); self.report() } }
        }
        if s.web_start_blocked {
            add("Allow Start from Web") { self.act("/allow-web") }
        } else {
            add("Stop for Good") {
                if confirm("Stop voxl for good?", "It stays off, also after a restart of the Mac, and can't be started from the web until you allow it again here.", "Stop for Good") { self.act("/stop-for-good") }
            }
        }
        let auto = NSMenuItem(title: "Stop When Nobody Watches", action: nil, keyEquivalent: "")
        let sub = NSMenu()
        sub.autoenablesItems = false
        for m in Array(Set([0, 5, 15, 30, 60, s.auto_stop_minutes])).sorted() {
            let i = NSMenuItem(title: m == 0 ? "Never" : "After \(m) Minutes", action: #selector(fire(_:)), keyEquivalent: "")
            i.target = self
            i.state = m == s.auto_stop_minutes ? .on : .off
            i.representedObject = { self.act("/config", ["auto_stop_minutes": m]) } as () -> Void
            sub.addItem(i)
        }
        auto.submenu = sub
        menu.addItem(auto)
        menu.addItem(.separator())
        let ts = s.tailscale
        switch ts.state {
        case "running":
            add("Copy Address") { copyText(ts.url) }
            add("Open in Browser") { if let u = URL(string: ts.url) { NSWorkspace.shared.open(u) } }
        case "needs-login": add("Connect to Tailscale…") { Task { await self.model.connect(); self.report() } }
        case "off": add("Not published on Tailscale")
        default: add(ts.error.isEmpty ? "Tailscale: connecting…" : "Tailscale: " + String(ts.error.prefix(60)))
        }
        menu.addItem(.separator())
        let conns = Connections.shared
        Task { await conns.refreshPeers() } // for the next time the menu opens
        let online = conns.peers.filter(\.online)
        add(online.isEmpty ? "Connect to a Mac" : "Connect to")
        for p in online {
            let open = conns.viewers.contains { $0.url.host == p.name }
            add("    " + p.label + (open ? " (open)" : "")) { if let u = URL(string: p.url + "/") { conns.open(u) } }
        }
        add("    Other Address…") { conns.askAndOpen() }
        add(conns.viewers.isEmpty ? "All Connections" : "All Connections (\(conns.viewers.count))") { conns.showOverview() }
        menu.addItem(.separator())
        add("Settings…") { self.openSettings() }
        add("Open Log") { Files.openLog(Files.voxlLog) }
        add("Quit Voxl Control") { NSApp.terminate(nil) }
    }

    @objc func fire(_ i: NSMenuItem) { (i.representedObject as? () -> Void)?() }

    func okToStop(_ s: VoxlState) -> Bool {
        s.viewers == 0 || confirm("Stop voxl?", "\(s.viewers == 1 ? "1 viewer is" : "\(s.viewers) viewers are") connected and will be cut off.", "Stop")
    }

    func act(_ path: String, _ body: [String: Any] = [:]) {
        Task {
            await model.post(path, body)
            await model.loadConfig()
            report()
        }
    }

    func report() {
        guard !model.error.isEmpty, window?.isVisible != true else { return }
        let a = NSAlert()
        a.messageText = "That did not work"
        a.informativeText = model.error
        model.error = ""
        NSApp.activate(ignoringOtherApps: true)
        a.runModal()
    }

    func openSettings() {
        if window == nil {
            let w = NSWindow(contentViewController: NSHostingController(rootView: SettingsView(model: model)))
            w.title = "Voxl Control"
            w.styleMask = [.titled, .closable, .miniaturizable]
            w.isReleasedWhenClosed = false
            w.center()
            NotificationCenter.default.addObserver(forName: NSWindow.willCloseNotification, object: w, queue: .main) { [weak self] _ in
                MainActor.assumeIsolated { self?.window = nil } // frees the views while the app idles
            }
            window = w
        }
        NSApp.activate(ignoringOtherApps: true)
        window?.makeKeyAndOrderFront(nil)
    }

    /// Development aid: draws each settings tab to a PNG without showing a window.
    func snapshot(_ dir: String) async {
        await model.loadConfig()
        await model.loadLegacy()
        if let d = try? Client.request("GET", "/state") { model.state = try? JSONDecoder().decode(VoxlState.self, from: d) }
        for i in 0..<6 {
            let v = NSHostingView(rootView: SettingsView(model: model, tab: i).background(Color(nsColor: .windowBackgroundColor)))
            v.frame = NSRect(x: 0, y: 0, width: 600, height: 620)
            let w = NSWindow(contentRect: v.frame, styleMask: [.titled], backing: .buffered, defer: false)
            w.contentView = v
            v.layoutSubtreeIfNeeded()
            try? await Task.sleep(nanoseconds: 900_000_000)
            if let rep = v.bitmapImageRepForCachingDisplay(in: v.bounds) {
                v.cacheDisplay(in: v.bounds, to: rep)
                try? rep.representation(using: .png, properties: [:])?.write(to: URL(fileURLWithPath: "\(dir)/tab\(i).png"))
            }
        }
        NSApp.terminate(nil)
    }
}

let app = NSApplication.shared
let delegate = MainActor.assumeIsolated { AppDelegate() }
app.delegate = delegate
app.setActivationPolicy(.accessory)
app.run()
