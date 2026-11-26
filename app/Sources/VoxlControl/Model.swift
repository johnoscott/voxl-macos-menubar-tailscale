import AppKit
import Combine

struct TailscaleState: Codable, Equatable {
    var state = "off", name = "", url = "", login = "", auth_url = "", key_expiry = "", error = ""
}

struct VoxlState: Codable, Equatable {
    var voxl = "stopped"
    var pid = 0
    var viewers = 0
    var last_error = ""
    var restart_needed = false
    var password_set = false
    var screen_permission = "unknown"
    var input_permission = "unknown"
    var web_start_blocked = false
    var auto_stop_minutes = 0
    var auth = "tailscale"
    var tailscale = TailscaleState()
    var canStart: Bool { password_set || auth == "tailscale" }
}

struct VoxlConfig: Codable, Equatable {
    var port = 6901
    var file_transfers = "none"
    var files_root = ""
    var extra_hosts: [String] = []
    var read_only = false
    var display = ""
    var audio = true
    var clipboard = "true"
    var extra_flags: [String] = []
    var start_at_login = true
    var restart_on_crash = true
    var auto_stop_minutes = 0
    var web_start_blocked = false
    var auth = "tailscale"
    var publish = true
    var hostname = ""
    var allowed_logins: [String] = []

    /// Only the settings that differ, so an open window never overwrites a change made elsewhere.
    func changes(from old: VoxlConfig) -> [String: Any] {
        func dict(_ c: VoxlConfig) -> [String: Any] {
            (try? JSONSerialization.jsonObject(with: JSONEncoder().encode(c))) as? [String: Any] ?? [:]
        }
        let o = dict(old)
        return dict(self).filter { !($0.value as AnyObject).isEqual(o[$0.key]) }
    }
}

@MainActor
final class Model: ObservableObject {
    @Published var state: VoxlState?
    @Published var config: VoxlConfig?
    @Published var legacyURL = ""
    @Published var busy = false
    @Published var error = ""

    func listen() {
        let t = Thread { [weak self] in
            while true {
                try? Client.events { line in
                    guard let s = try? JSONDecoder().decode(VoxlState.self, from: line) else { return }
                    DispatchQueue.main.async { MainActor.assumeIsolated { self?.state = s } }
                }
                DispatchQueue.main.async { MainActor.assumeIsolated { self?.state = nil } }
                Thread.sleep(forTimeInterval: 10) // only while the service is down
            }
        }
        t.stackSize = 512 * 1024
        t.start()
    }

    private func call(_ method: String, _ path: String, _ body: Data = Data()) async throws -> Data {
        try await withCheckedThrowingContinuation { k in
            DispatchQueue.global(qos: .userInitiated).async { k.resume(with: Result { try Client.request(method, path, body: body) }) }
        }
    }

    @discardableResult
    func post(_ path: String, _ body: [String: Any] = [:]) async -> Bool {
        busy = true
        defer { busy = false }
        do {
            _ = try await call("POST", path, JSONSerialization.data(withJSONObject: body))
            error = ""
            return true
        } catch {
            self.error = error.localizedDescription
            return false
        }
    }

    func loadConfig() async {
        do { config = try JSONDecoder().decode(VoxlConfig.self, from: await call("GET", "/config")) }
        catch { self.error = error.localizedDescription }
    }

    func loadLegacy() async {
        legacyURL = (try? JSONDecoder().decode([String: String].self, from: await call("GET", "/legacy")))?["url"] ?? ""
    }

    func connect() async {
        busy = true
        defer { busy = false }
        do {
            let d = try await call("POST", "/tailscale/login")
            let link = try JSONDecoder().decode([String: String].self, from: d)["url"] ?? ""
            guard let u = URL(string: link), u.scheme == "https", u.host == "login.tailscale.com" else {
                throw ClientError(message: "Unexpected login link")
            }
            error = ""
            NSWorkspace.shared.open(u)
        } catch { self.error = error.localizedDescription }
    }
}

enum Files {
    static let voxlLog = NSHomeDirectory() + "/Library/Logs/voxl.log"
    static let tsnetLog = NSHomeDirectory() + "/Library/Logs/voxl-tsnet.log"
    static func openLog(_ path: String) {
        let console = URL(fileURLWithPath: "/System/Applications/Utilities/Console.app")
        NSWorkspace.shared.open([URL(fileURLWithPath: path)], withApplicationAt: console, configuration: NSWorkspace.OpenConfiguration())
    }
}

@MainActor
func confirm(_ title: String, _ text: String, _ button: String) -> Bool {
    let a = NSAlert()
    a.messageText = title
    a.informativeText = text
    a.addButton(withTitle: button)
    a.addButton(withTitle: "Cancel")
    NSApp.activate(ignoringOtherApps: true)
    return a.runModal() == .alertFirstButtonReturn
}
