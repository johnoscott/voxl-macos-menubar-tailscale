import AppKit
import Combine
import SwiftUI
import WebKit

/// Another voxl node on the tailnet, from the service's /peers.
struct Peer: Codable, Equatable, Hashable {
    var name = "", url = "", online = false, os = ""
    var label: String { String(name.split(separator: ".").first ?? Substring(name)) }
}

/// Turns what the person typed into a voxl address. A bare name ("voxl-m1b") gets this tailnet's suffix, taken from our own node name.
func voxlURL(_ typed: String, ownNode: String) -> URL? {
    var s = typed.trimmingCharacters(in: .whitespacesAndNewlines)
    guard !s.isEmpty, !s.contains(" ") else { return nil }
    if !s.contains("://") { s = "https://" + s }
    guard var c = URLComponents(string: s), c.scheme?.lowercased() == "https", var host = c.host?.lowercased(), !host.isEmpty else { return nil }
    if !host.contains("."), let dot = ownNode.firstIndex(of: ".") {
        host += ownNode[dot...]
    }
    c.scheme = "https"
    c.host = host
    if c.path.isEmpty { c.path = "/" }
    c.user = nil
    c.password = nil
    return c.url
}

/// Every open connection, the recent addresses, and the app's switch between menu bar only and a regular app with windows.
@MainActor
final class Connections: ObservableObject {
    static let shared = Connections()
    @Published private(set) var viewers: [ViewerWindowController] = []
    @Published var peers: [Peer] = []
    weak var model: Model?
    var credentials: [String: URLCredential] = [:] // per host, for voxl password sign-in; memory only
    private var overview: NSWindow?
    private var mainMenuSet = false

    var ownNode: String { model?.state?.tailscale.name ?? "" }

    var recents: [String] {
        get { UserDefaults.standard.stringArray(forKey: "recentConnections") ?? [] }
        set { UserDefaults.standard.set(Array(newValue.prefix(12)), forKey: "recentConnections") }
    }

    func refreshPeers() async {
        let d = await withCheckedContinuation { k in
            DispatchQueue.global(qos: .userInitiated).async { k.resume(returning: try? Client.request("GET", "/peers")) }
        }
        if let d, let p = try? JSONDecoder().decode([Peer].self, from: d) { peers = p }
    }

    /// Opens a connection: as a tab of `tabOf`, as a tab of the frontmost viewer (`asTab`), or in a new window.
    func open(_ url: URL, tabOf: NSWindow? = nil, asTab: Bool = true) {
        if let existing = viewers.first(where: { $0.url.host == url.host }), tabOf == nil {
            existing.window?.makeKeyAndOrderFront(nil)
            NSApp.activate(ignoringOtherApps: true)
            return
        }
        becomeRegular()
        let v = ViewerWindowController(url: url)
        viewers.append(v)
        recents = [url.host ?? ""] + recents.filter { $0 != url.host }
        let target = tabOf ?? (asTab ? (NSApp.keyWindow?.windowController as? ViewerWindowController)?.window ?? viewers.dropLast().last?.window : nil)
        if let target, let w = v.window {
            target.addTabbedWindow(w, ordered: .above)
        }
        v.showWindow(nil)
        v.window?.makeKeyAndOrderFront(nil)
        if ProcessInfo.processInfo.environment["VOXL_DEBUG"] != nil {
            NSLog("open %@: %d tab(s) in its group", url.host ?? "", v.window?.tabbedWindows?.count ?? 1)
        }
        NSApp.activate(ignoringOtherApps: true)
    }

    func closed(_ v: ViewerWindowController) {
        viewers.removeAll { $0 === v }
        settle()
    }

    /// Asks for an address, offering the voxl Macs on the tailnet and recent ones.
    func askAndOpen(tabOf: NSWindow? = nil, asTab: Bool = true) {
        Task {
            await refreshPeers()
            let a = NSAlert()
            a.messageText = "Connect to a Mac"
            a.informativeText = "A Tailscale name (voxl-m1b), a full name, or an https address."
            let box = NSComboBox(frame: NSRect(x: 0, y: 0, width: 320, height: 26))
            let names = peers.map { $0.online ? $0.label : "\($0.label) (offline)" } + recents.filter { r in !peers.contains { $0.name == r } }
            box.addItems(withObjectValues: names)
            box.completes = true
            box.stringValue = peers.first(where: { p in p.online && !viewers.contains { $0.url.host == p.name } })?.label ?? ""
            a.accessoryView = box
            a.addButton(withTitle: "Connect")
            a.addButton(withTitle: "Cancel")
            a.window.initialFirstResponder = box
            NSApp.activate(ignoringOtherApps: true)
            guard a.runModal() == .alertFirstButtonReturn else { return }
            let typed = box.stringValue.replacingOccurrences(of: " (offline)", with: "")
            guard let u = voxlURL(typed, ownNode: ownNode) else {
                let e = NSAlert()
                e.messageText = "That is not an address"
                e.informativeText = "Type a Tailscale name such as voxl-m1b, or an https:// address."
                e.runModal()
                return
            }
            open(u, tabOf: tabOf, asTab: asTab)
        }
    }

    // MARK: overview

    func toggleOverview() {
        if let o = overview, o.isVisible {
            o.close()
            return
        }
        showOverview()
    }

    func showOverview() {
        becomeRegular()
        if overview == nil {
            let w = NSWindow(contentRect: NSRect(x: 0, y: 0, width: 980, height: 640), styleMask: [.titled, .closable, .miniaturizable, .resizable], backing: .buffered, defer: false)
            let host = NSHostingController(rootView: OverviewView(connections: self))
            host.sizingOptions = [] // keep the window's size, not the grid's smallest
            w.contentViewController = host
            w.setContentSize(NSSize(width: 980, height: 640))
            w.title = "All Connections"
            w.tabbingMode = .disallowed
            w.isReleasedWhenClosed = false
            w.setFrameAutosaveName("voxl-overview")
            if !w.setFrameUsingName("voxl-overview") || w.frame.width < 600 { // first time, or a saved frame from the too-small 0.2 build
                w.setContentSize(NSSize(width: 980, height: 640))
                w.center()
            }
            NotificationCenter.default.addObserver(forName: NSWindow.willCloseNotification, object: w, queue: .main) { [weak self] _ in
                MainActor.assumeIsolated {
                    self?.overview = nil // stops the thumbnails
                    self?.settle()
                }
            }
            overview = w
        }
        overview?.makeKeyAndOrderFront(nil)
        NSApp.activate(ignoringOtherApps: true)
    }

    // MARK: menu bar app ⇄ regular app

    /// Windows need a Dock icon and a main menu (tabs, Window menu, shortcuts); the menu bar app goes back to accessory when they close.
    func becomeRegular() {
        if !mainMenuSet {
            NSApp.mainMenu = makeMainMenu()
            mainMenuSet = true
        }
        if NSApp.activationPolicy() != .regular { NSApp.setActivationPolicy(.regular) }
    }

    func settle() {
        DispatchQueue.main.async {
            MainActor.assumeIsolated {
                if self.viewers.isEmpty && self.overview == nil && NSApp.activationPolicy() == .regular {
                    NSApp.setActivationPolicy(.accessory)
                }
            }
        }
    }

    private func makeMainMenu() -> NSMenu {
        let main = NSMenu()
        func menu(_ title: String, _ items: [NSMenuItem]) -> NSMenu {
            let top = NSMenuItem(title: title, action: nil, keyEquivalent: "")
            let m = NSMenu(title: title)
            items.forEach(m.addItem)
            top.submenu = m
            main.addItem(top)
            return m
        }
        func item(_ t: String, _ a: Selector?, _ k: String = "", _ mods: NSEvent.ModifierFlags = .command) -> NSMenuItem {
            let i = NSMenuItem(title: t, action: a, keyEquivalent: k)
            i.keyEquivalentModifierMask = mods
            return i
        }
        _ = menu("Voxl Control", [
            item("About Voxl Control", #selector(NSApplication.orderFrontStandardAboutPanel(_:))),
            .separator(),
            item("Settings…", #selector(AppDelegate.showSettings(_:)), ","),
            .separator(),
            item("Hide Voxl Control", #selector(NSApplication.hide(_:)), "h"),
            item("Quit Voxl Control", #selector(NSApplication.terminate(_:)), "q"),
        ])
        _ = menu("File", [
            item("New Connection…", #selector(AppDelegate.newConnectionWindow(_:)), "n"),
            item("New Tab…", #selector(NSResponder.newWindowForTab(_:)), "t"),
            .separator(),
            item("Close", #selector(NSWindow.performClose(_:)), "w"),
        ])
        _ = menu("Edit", [
            item("Undo", Selector(("undo:")), "z"),
            item("Redo", Selector(("redo:")), "z", [.command, .shift]),
            .separator(),
            item("Cut", #selector(NSText.cut(_:)), "x"),
            item("Copy", #selector(NSText.copy(_:)), "c"),
            item("Paste", #selector(NSText.paste(_:)), "v"),
            item("Select All", #selector(NSText.selectAll(_:)), "a"),
        ])
        _ = menu("View", [
            item("Show All Connections", #selector(AppDelegate.showOverview(_:)), "o", [.command, .shift]),
            item("Reload", #selector(ViewerWindowController.reload(_:)), "r"),
            .separator(),
            item("Enter Full Screen", #selector(NSWindow.toggleFullScreen(_:)), "f", [.command, .control]),
        ])
        let win = menu("Window", [
            item("Minimize", #selector(NSWindow.performMiniaturize(_:)), "m"),
            item("Zoom", #selector(NSWindow.performZoom(_:))),
            .separator(),
            item("Bring All to Front", #selector(NSApplication.arrangeInFront(_:))),
        ])
        NSApp.windowsMenu = win // AppKit adds the tab items and the window list
        return main
    }
}

// MARK: one connection

@MainActor
final class ViewerWindowController: NSWindowController, NSWindowDelegate, WKNavigationDelegate, WKUIDelegate, NSToolbarDelegate {
    let url: URL
    let web: WKWebView
    private var failed = false

    var shortName: String { String((url.host ?? "").split(separator: ".").first ?? "") }

    init(url: URL) {
        self.url = url
        let cfg = WKWebViewConfiguration()
        cfg.mediaTypesRequiringUserActionForPlayback = [] // voxl's sound starts without a click
        cfg.preferences.isElementFullscreenEnabled = true
        cfg.applicationNameForUserAgent = "VoxlControl"
        web = WKWebView(frame: NSRect(x: 0, y: 0, width: 1280, height: 800), configuration: cfg)
        web.allowsMagnification = false
        let w = NSWindow(contentRect: NSRect(x: 0, y: 0, width: 1280, height: 800), styleMask: [.titled, .closable, .miniaturizable, .resizable, .fullSizeContentView], backing: .buffered, defer: false)
        w.tabbingIdentifier = "voxl-viewer"
        w.tabbingMode = .automatic
        w.isReleasedWhenClosed = false
        w.contentView = web
        w.title = String((url.host ?? "").split(separator: ".").first ?? "")
        w.subtitle = url.host ?? ""
        w.titlebarAppearsTransparent = false
        w.collectionBehavior.insert(.fullScreenPrimary)
        super.init(window: w)
        w.delegate = self
        web.navigationDelegate = self
        web.uiDelegate = self
        let tb = NSToolbar(identifier: "voxl-viewer")
        tb.delegate = self
        tb.displayMode = .iconOnly
        w.toolbar = tb
        w.toolbarStyle = .unified
        w.setFrameAutosaveName("voxl-viewer")
        if !w.setFrameUsingName("voxl-viewer") { w.center() }
        web.load(URLRequest(url: url))
    }

    required init?(coder: NSCoder) { fatalError() }

    // The tab bar's + button and ⌘T.
    @objc override func newWindowForTab(_ sender: Any?) {
        Connections.shared.askAndOpen(tabOf: window)
    }

    @objc func reload(_ sender: Any?) {
        failed = false
        web.load(URLRequest(url: url))
    }

    @objc func overview(_ sender: Any?) { Connections.shared.toggleOverview() }

    func windowWillClose(_ n: Notification) {
        web.stopLoading()
        web.loadHTMLString("", baseURL: nil) // ends voxl's stream now, not when the view is freed
        Connections.shared.closed(self)
    }

    func windowDidBecomeKey(_ n: Notification) { window?.makeFirstResponder(web) }

    // MARK: toolbar

    private let overviewID = NSToolbarItem.Identifier("overview"), reloadID = NSToolbarItem.Identifier("reload")

    func toolbarDefaultItemIdentifiers(_ t: NSToolbar) -> [NSToolbarItem.Identifier] { [.flexibleSpace, reloadID, overviewID] }
    func toolbarAllowedItemIdentifiers(_ t: NSToolbar) -> [NSToolbarItem.Identifier] { [.flexibleSpace, .space, reloadID, overviewID] }
    func toolbar(_ t: NSToolbar, itemForItemIdentifier id: NSToolbarItem.Identifier, willBeInsertedIntoToolbar: Bool) -> NSToolbarItem? {
        let i = NSToolbarItem(itemIdentifier: id)
        i.target = self
        i.isBordered = true
        if id == overviewID {
            i.label = "All Connections"
            i.toolTip = "Show all connections in a grid (⇧⌘O)"
            i.image = NSImage(systemSymbolName: "square.grid.2x2", accessibilityDescription: i.label)
            i.action = #selector(overview(_:))
        } else {
            i.label = "Reload"
            i.toolTip = "Reconnect"
            i.image = NSImage(systemSymbolName: "arrow.clockwise", accessibilityDescription: i.label)
            i.action = #selector(reload(_:))
        }
        return i
    }

    // MARK: web view

    func webView(_ w: WKWebView, respondTo challenge: URLAuthenticationChallenge) async -> (URLSession.AuthChallengeDisposition, URLCredential?) {
        let m = challenge.protectionSpace.authenticationMethod
        guard m == NSURLAuthenticationMethodHTTPBasic || m == NSURLAuthenticationMethodDefault else { return (.performDefaultHandling, nil) }
        let host = challenge.protectionSpace.host
        if challenge.previousFailureCount == 0, let c = Connections.shared.credentials[host] { return (.useCredential, c) }
        let a = NSAlert()
        a.messageText = "voxl password for \(shortName)"
        a.informativeText = challenge.previousFailureCount > 0 ? "That password did not work." : "This Mac signs in with voxl's password."
        let f = NSSecureTextField(frame: NSRect(x: 0, y: 0, width: 260, height: 24))
        a.accessoryView = f
        a.addButton(withTitle: "Sign In")
        a.addButton(withTitle: "Cancel")
        a.window.initialFirstResponder = f
        guard let win = window else { return (.cancelAuthenticationChallenge, nil) }
        let r = await a.beginSheetModal(for: win)
        guard r == .alertFirstButtonReturn, !f.stringValue.isEmpty else { return (.cancelAuthenticationChallenge, nil) }
        let c = URLCredential(user: "", password: f.stringValue, persistence: .forSession)
        Connections.shared.credentials[host] = c
        return (.useCredential, c)
    }

    func webView(_ w: WKWebView, didFinish n: WKNavigation!) {
        guard ProcessInfo.processInfo.environment["VOXL_DEBUG"] != nil else { return }
        let host = url.host ?? ""
        DispatchQueue.main.asyncAfter(deadline: .now() + 6) { [weak self] in
            let js = "JSON.stringify({vd: typeof VideoDecoder, path: location.pathname, canvases: [...document.querySelectorAll('canvas,video')].map(e => (e.width||e.videoWidth) + 'x' + (e.height||e.videoHeight)), text: document.body.innerText.slice(0, 120)})"
            self?.web.evaluateJavaScript(js) { r, e in NSLog("page %@: %@", host, String(describing: r ?? e as Any)) }
        }
    }

    func webView(_ w: WKWebView, didFailProvisionalNavigation n: WKNavigation!, withError e: Error) { showError(e) }
    func webView(_ w: WKWebView, didFail n: WKNavigation!, withError e: Error) { showError(e) }

    func webViewWebContentProcessDidTerminate(_ w: WKWebView) { reload(nil) }

    // voxl opens nothing in new windows; anything that tries goes to the browser.
    func webView(_ w: WKWebView, createWebViewWith c: WKWebViewConfiguration, for a: WKNavigationAction, windowFeatures: WKWindowFeatures) -> WKWebView? {
        if let u = a.request.url, u.scheme == "https" { NSWorkspace.shared.open(u) }
        return nil
    }

    func webView(_ w: WKWebView, decideMediaCapturePermissionsFor origin: WKSecurityOrigin, initiatedBy f: WKFrameInfo, type: WKMediaCaptureType) async -> WKPermissionDecision {
        origin.host == url.host ? .prompt : .deny
    }

    private func showError(_ e: Error) {
        let ns = e as NSError
        if ns.code == NSURLErrorCancelled || failed { return }
        failed = true
        let esc = { (s: String) in s.replacingOccurrences(of: "&", with: "&amp;").replacingOccurrences(of: "<", with: "&lt;") }
        let html = """
        <!doctype html><meta name=color-scheme content="light dark"><body style="font:15px -apple-system;display:grid;place-items:center;height:90vh;margin:0">
        <div style="max-width:440px"><h2>Can't reach \(esc(shortName))</h2><p>\(esc(ns.localizedDescription))</p>
        <p style="color:gray">Check that Tailscale is connected on this Mac and that \(esc(url.host ?? "")) is online. Reload with ⌘R.</p></div>
        """
        web.loadHTMLString(html, baseURL: nil)
    }
}

// MARK: overview grid

/// A small, slowly refreshed picture of one connection. It asks voxl to wait for a change (/wait), so a still screen costs nothing.
@MainActor
final class Thumbnail: ObservableObject {
    @Published var image: NSImage?
    @Published var note = "Loading…"
    private var task: Task<Void, Never>?
    let url: URL

    init(url: URL) { self.url = url }

    func start() {
        guard task == nil else { return }
        let base = url
        task = Task { [weak self] in
            let s = URLSession(configuration: .ephemeral)
            var since: String?
            while !Task.isCancelled {
                if let since {
                    var c = URLComponents(url: base.appendingPathComponent("wait"), resolvingAgainstBaseURL: false)!
                    c.queryItems = [.init(name: "change", value: nil), .init(name: "since", value: since), .init(name: "timeout", value: "15000")]
                    let ok = (try? await s.data(for: Self.req(c.url!, timeout: 25)))
                        .map { ($0.1 as? HTTPURLResponse)?.statusCode == 200 } ?? false
                    if !ok { try? await Task.sleep(nanoseconds: 3_000_000_000) }
                }
                if Task.isCancelled { break }
                do {
                    let (d, r) = try await s.data(for: Self.req(base.appendingPathComponent("screenshot"), timeout: 20))
                    let h = r as? HTTPURLResponse
                    if h?.statusCode == 200, (h?.value(forHTTPHeaderField: "Content-Type") ?? "").hasPrefix("image/"), let img = Self.small(d) {
                        self?.image = img
                        self?.note = ""
                        since = h?.value(forHTTPHeaderField: "X-Voxl-Seq") ?? since ?? "0"
                    } else {
                        self?.note = h?.statusCode == 401 ? "Needs the voxl password: open it once" : "voxl is off"
                        since = nil
                        try? await Task.sleep(nanoseconds: 5_000_000_000)
                    }
                } catch {
                    self?.note = "Can't reach it"
                    since = nil
                    try? await Task.sleep(nanoseconds: 5_000_000_000)
                }
                try? await Task.sleep(nanoseconds: 1_000_000_000) // at most one picture a second
            }
        }
    }

    func stop() {
        task?.cancel()
        task = nil
    }

    @Published var starting = false
    var isOff: Bool { note == "voxl is off" }

    /// Starts voxl on that Mac through its control page, as the page's own Start button does.
    func startRemote() {
        starting = true
        note = "Starting…"
        let u = url.appendingPathComponent("_voxl/api/start")
        Task {
            var r = Self.req(u, timeout: 30)
            r.httpMethod = "POST"
            r.setValue("1", forHTTPHeaderField: "X-Voxl-Control")
            r.setValue("application/json", forHTTPHeaderField: "Content-Type")
            r.setValue("https://" + (url.host ?? ""), forHTTPHeaderField: "Origin")
            r.httpBody = Data("{}".utf8)
            let res = try? await URLSession.shared.data(for: r)
            let code = (res?.1 as? HTTPURLResponse)?.statusCode ?? 0
            starting = false
            if code != 200 {
                let msg = res.flatMap { try? JSONDecoder().decode([String: String].self, from: $0.0) }?["error"]
                note = msg ?? "Could not start it"
                return
            }
            stop()
            start() // fetch a picture now
            for v in Connections.shared.viewers where v.url.host == url.host { v.reload(nil) } // leave the control page
        }
    }

    private static func req(_ u: URL, timeout: TimeInterval) -> URLRequest {
        var r = URLRequest(url: u, timeoutInterval: timeout)
        if let host = u.host, let c = MainActor.assumeIsolated({ Connections.shared.credentials[host] }), let pw = c.password {
            r.setValue("Basic " + Data(":\(pw)".utf8).base64EncodedString(), forHTTPHeaderField: "Authorization")
        }
        return r
    }

    /// Screenshots are full size (a 4K screen is about 2 MB); keep only a small copy.
    nonisolated private static func small(_ d: Data) -> NSImage? {
        guard let src = CGImageSourceCreateWithData(d as CFData, nil),
              let cg = CGImageSourceCreateThumbnailAtIndex(src, 0, [kCGImageSourceCreateThumbnailFromImageAlways: true, kCGImageSourceThumbnailMaxPixelSize: 960] as CFDictionary)
        else { return nil }
        return NSImage(cgImage: cg, size: NSSize(width: cg.width, height: cg.height))
    }
}

struct OverviewView: View {
    @ObservedObject var connections: Connections
    @StateObject private var thumbs = ThumbStore()

    var body: some View {
        let notOpen = connections.peers.filter { p in !connections.viewers.contains { $0.url.host == p.name } }
        ScrollView {
            if connections.viewers.isEmpty {
                Text("No connections are open.").foregroundStyle(.secondary).padding(.top, 40)
            }
            LazyVGrid(columns: [GridItem(.adaptive(minimum: 300), spacing: 16)], spacing: 16) {
                ForEach(connections.viewers, id: \.url) { v in
                    Tile(thumb: thumbs.thumb(v.url), title: v.shortName, subtitle: v.url.host ?? "") {
                        v.window?.makeKeyAndOrderFront(nil)
                    }
                }
            }
            .padding(16)
            if !notOpen.isEmpty {
                VStack(alignment: .leading, spacing: 8) {
                    Text("Other voxl Macs").font(.headline)
                    ForEach(notOpen, id: \.name) { p in
                        HStack {
                            Circle().fill(p.online ? Color.green : Color.gray).frame(width: 8, height: 8)
                            Text(p.label)
                            Text(p.online ? "" : "offline").foregroundStyle(.secondary)
                            Spacer()
                            Button("Open") { if let u = URL(string: p.url + "/") { connections.open(u) } }.disabled(!p.online)
                        }
                    }
                }
                .padding([.horizontal, .bottom], 16)
            }
        }
        .frame(minWidth: 360, minHeight: 260)
        .task { await connections.refreshPeers() }
        .onChange(of: connections.viewers.map(\.url)) { _, urls in thumbs.keep(Set(urls)) }
        .onDisappear { thumbs.keep([]) }
        .toolbar {
            ToolbarItem {
                Button { connections.askAndOpen(asTab: true) } label: { Label("Connect", systemImage: "plus") }.help("Connect to another Mac")
            }
        }
    }
}

@MainActor
final class ThumbStore: ObservableObject {
    private var all: [URL: Thumbnail] = [:]
    func thumb(_ u: URL) -> Thumbnail {
        if let t = all[u] { return t }
        let t = Thumbnail(url: u)
        all[u] = t
        t.start()
        return t
    }
    func keep(_ urls: Set<URL>) {
        for (u, t) in all where !urls.contains(u) {
            t.stop()
            all[u] = nil
        }
    }
}

struct Tile: View {
    @ObservedObject var thumb: Thumbnail
    let title: String, subtitle: String
    let action: () -> Void
    @State private var hover = false

    var body: some View {
        Button(action: action) {
            VStack(alignment: .leading, spacing: 6) {
                ZStack {
                    RoundedRectangle(cornerRadius: 8).fill(Color.black.opacity(0.85))
                    if let img = thumb.image {
                        Image(nsImage: img).resizable().aspectRatio(contentMode: .fit).opacity(thumb.note.isEmpty ? 1 : 0.4)
                    }
                    if !thumb.note.isEmpty {
                        VStack(spacing: 8) {
                            Text(thumb.note).foregroundStyle(.white).font(.callout)
                            if thumb.isOff { Button("Start voxl") { thumb.startRemote() }.disabled(thumb.starting) }
                        }
                    }
                }
                .aspectRatio(16 / 10, contentMode: .fit)
                .clipShape(RoundedRectangle(cornerRadius: 8))
                .overlay(RoundedRectangle(cornerRadius: 8).stroke(hover ? Color.accentColor : Color.secondary.opacity(0.3), lineWidth: hover ? 3 : 1))
                HStack(alignment: .firstTextBaseline) {
                    Text(title).font(.headline)
                    Text(subtitle).font(.caption).foregroundStyle(.secondary).lineLimit(1).truncationMode(.middle)
                }
            }
        }
        .buttonStyle(.plain)
        .onHover { hover = $0 }
        .help("Show \(title)")
    }
}
