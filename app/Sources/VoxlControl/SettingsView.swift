import ServiceManagement
import SwiftUI

struct SettingsView: View {
    @ObservedObject var model: Model
    @State var draft = VoxlConfig()
    @State var base = VoxlConfig()
    @State var tab: Int
    @State private var loaded = false

    init(model: Model, tab: Int = 0) {
        self.model = model
        _tab = State(initialValue: tab)
        if let c = model.config { _draft = State(initialValue: c); _base = State(initialValue: c); _loaded = State(initialValue: true) }
    }

    var body: some View {
        VStack(spacing: 0) {
            TabView(selection: $tab) {
                VoxlTab(model: model, draft: $draft).tabItem { Text("voxl") }.tag(0)
                AccessTab(model: model, draft: $draft).tabItem { Text("Access") }.tag(1)
                StartupTab(draft: $draft).tabItem { Text("Startup") }.tag(2)
                TailscaleTab(model: model, draft: $draft).tabItem { Text("Tailscale") }.tag(3)
                PermissionsTab(model: model).tabItem { Text("Permissions") }.tag(4)
                LogsTab(model: model).tabItem { Text("Logs") }.tag(5)
            }
            .padding([.horizontal, .top], 12)
            .disabled(!loaded)
            footer
        }
        .frame(width: 600, height: 620)
        .task { await reload() }
        .onReceive(model.$config) { c in
            guard let c else { return }
            if draft == base { draft = c }
            base = c
            loaded = true
        }
    }

    private var footer: some View {
        HStack(spacing: 10) {
            if !model.error.isEmpty {
                Label(model.error, systemImage: "exclamationmark.triangle").foregroundStyle(.red).lineLimit(2)
            } else if model.state == nil {
                Text("The voxl-tsnet service is not running").foregroundStyle(.secondary)
            } else if model.state?.restart_needed == true && draft == base {
                Text("Restart voxl to apply the changes").foregroundStyle(.secondary)
                Button("Restart Now") { Task { await restart(model) } }
            }
            Spacer()
            if model.busy { ProgressView().controlSize(.small) }
            Button("Revert") { draft = base }.disabled(draft == base)
            Button("Save") { Task { await save() } }.keyboardShortcut("s").disabled(draft == base || model.busy || !loaded)
                .buttonStyle(.borderedProminent)
        }
        .padding(12)
    }

    private func reload() async {
        await model.loadConfig()
        await model.loadLegacy()
    }

    private func save() async {
        if base.publish && !draft.publish,
           !confirm("Stop publishing on Tailscale?", "Anyone connected over this address is cut off, including you.", "Stop Publishing") { return }
        if base.publish && draft.publish && draft.hostname != base.hostname,
           !confirm("Change the address?", "The old address stops working and viewers are cut off. voxl then needs a restart.", "Change Address") { return }
        if base.file_transfers == "none" && draft.file_transfers != "none",
           !confirm("Allow file transfer?", "Anyone signed in to voxl can then use \(draft.files_root.isEmpty ? "your whole home folder" : draft.files_root).", "Allow") { return }
        let added = draft.allowed_logins.filter { !base.allowed_logins.contains($0) }
        if draft.auth == "tailscale", !added.isEmpty,
           !confirm("Give \(added.joined(separator: ", ")) full control?", "They can see and use this Mac without a password.", "Allow") { return }
        if draft.auth != base.auth,
           !confirm("Change how viewers sign in?", "Connected viewers are disconnected. voxl needs a restart to finish the change.", "Change") { return }
        let sent = draft
        if await model.post("/config", sent.changes(from: base)) {
            base = sent
            await model.loadConfig()
            if let c = model.config { draft = c; base = c }
        }
    }
}

@MainActor
func restart(_ model: Model) async {
    if let v = model.state?.viewers, v > 0,
       !confirm("Restart voxl?", "\(v == 1 ? "1 viewer is" : "\(v) viewers are") connected and will be disconnected for a few seconds.", "Restart") { return }
    await model.post("/restart")
}

/// Edits a list of strings as one line each.
struct ListField: View {
    let title: String
    let prompt: String
    @Binding var items: [String]
    @State private var text = ""
    var body: some View {
        TextField(title, text: $text, prompt: Text(prompt))
            .onAppear { text = items.joined(separator: " ") }
            .onChange(of: text) { _, t in
                let n = t.split(whereSeparator: { $0 == " " || $0 == "," }).map(String.init)
                if n != items { items = n }
            }
            .onChange(of: items) { _, i in
                if text.split(whereSeparator: { $0 == " " || $0 == "," }).map(String.init) != i { text = i.joined(separator: " ") }
            }
    }
}

struct Note: View {
    let text: String
    init(_ t: String) { text = t }
    var body: some View { Text(text).font(.callout).foregroundStyle(.secondary).fixedSize(horizontal: false, vertical: true) }
}

struct VoxlTab: View {
    @ObservedObject var model: Model
    @Binding var draft: VoxlConfig
    var body: some View {
        Form {
            Section("Connection") {
                TextField("Port", value: $draft.port, format: .number.grouping(.never))
                LabeledContent("Listens on", value: "127.0.0.1 (this Mac only)")
                LabeledContent("Answers to", value: model.state?.tailscale.name.nonEmpty ?? "this Mac only")
                ListField(title: "Extra host names", prompt: "none", items: $draft.extra_hosts)
            }
            Section("File transfer") {
                Picker("Viewers may", selection: $draft.file_transfers) {
                    Text("Not transfer files").tag("none")
                    Text("Download").tag("download")
                    Text("Upload").tag("upload")
                    Text("Upload and download").tag("upload,download")
                }
                if draft.file_transfers != "none" {
                    TextField("Folder", text: $draft.files_root, prompt: Text("whole home folder"))
                    Label("Anyone signed in can reach everything in this folder.", systemImage: "exclamationmark.triangle").foregroundStyle(.orange)
                }
            }
            Section("Screen") {
                Toggle("Watch only", isOn: $draft.read_only)
                Toggle("Send sound", isOn: $draft.audio)
                Picker("Clipboard", selection: $draft.clipboard) {
                    Text("Both ways").tag("true")
                    Text("Into the Mac").tag("in")
                    Text("Out of the Mac").tag("out")
                    Text("Off").tag("false")
                }
                TextField("Display", text: $draft.display, prompt: Text("main display"))
                ListField(title: "Extra flags", prompt: "--crf=20 --framerate=30", items: $draft.extra_flags)
            }
        }
        .formStyle(.grouped)
    }
}

struct AccessTab: View {
    @ObservedObject var model: Model
    @Binding var draft: VoxlConfig
    @State private var pw1 = ""
    @State private var pw2 = ""
    @State private var pwSaved = false

    private var explanation: String {
        switch draft.auth {
        case "tailscale": "Tailscale says whose device is asking. Anyone holding one of your unlocked devices can use this Mac; no password is asked."
        case "tailscale+password": "Only allowed Tailscale logins reach voxl, and they still type the voxl password."
        default: "Anyone who can reach this address on your tailnet can try the voxl password."
        }
    }

    var body: some View {
        Form {
            Section("Sign-in") {
                Picker("Sign in with", selection: $draft.auth) {
                    Text("Tailscale").tag("tailscale")
                    Text("Tailscale and voxl password").tag("tailscale+password")
                    Text("voxl password").tag("password")
                }
                Note(explanation)
            }
            Section(draft.auth == "password" ? "Who may start and stop voxl from the web" : "Who may use voxl") {
                LabeledContent("Your own devices", value: model.state?.tailscale.login.nonEmpty ?? "your Tailscale login")
                ListField(title: "Also allow", prompt: "name@example.com", items: $draft.allowed_logins)
                Note("Tagged devices are never allowed.")
            }
            Section(draft.auth == "tailscale" ? "voxl password (not used now)" : "voxl password") {
                SecureField(model.state?.password_set == true ? "New password" : "Password", text: $pw1)
                SecureField("Again", text: $pw2)
                HStack {
                    Note(pwSaved ? (draft.auth == "tailscale" ? "Saved." : "Saved. Restart voxl to use it.") : "At least 12 characters. Kept in the Keychain.")
                    Spacer()
                    Button("Set Password") {
                        Task {
                            if await model.post("/password", ["password": pw1]) { pw1 = ""; pw2 = ""; pwSaved = true }
                        }
                    }.disabled(pw1.count < 12 || pw1 != pw2)
                }
            }
        }
        .formStyle(.grouped)
    }
}

struct StartupTab: View {
    @Binding var draft: VoxlConfig
    @State private var appAtLogin = SMAppService.mainApp.status == .enabled
    @State private var loginError = ""
    var body: some View {
        Form {
            Section("voxl") {
                Toggle("Start voxl at login", isOn: $draft.start_at_login)
                Toggle("Restart after a crash", isOn: $draft.restart_on_crash)
                Picker("Stop when nobody watches", selection: $draft.auto_stop_minutes) {
                    Text("Never").tag(0)
                    ForEach(Array(Set([5, 15, 30, 60, draft.auto_stop_minutes])).filter { $0 > 0 }.sorted(), id: \.self) { Text("After \($0) minutes").tag($0) }
                }
                Note("While voxl is off, its address shows a Start button to the people allowed under Access.")
            }
            Section("This app") {
                Toggle("Open Voxl Control at login", isOn: $appAtLogin)
                    .onChange(of: appAtLogin) { _, on in
                        do {
                            if on { try SMAppService.mainApp.register() } else { try SMAppService.mainApp.unregister() }
                            loginError = ""
                        } catch { loginError = error.localizedDescription }
                    }
                if !loginError.isEmpty { Note(loginError) }
            }
        }
        .formStyle(.grouped)
    }
}

struct TailscaleTab: View {
    @ObservedObject var model: Model
    @Binding var draft: VoxlConfig
    private var ts: TailscaleState { model.state?.tailscale ?? TailscaleState() }

    private var stateText: String {
        ["off": "Off", "starting": "Connecting…", "needs-login": "Waiting for you to log in", "needs-approval": "Waiting for approval in the admin console",
         "running": "Connected", "error": "Error"][ts.state] ?? ts.state
    }

    private var expiry: (text: String, soon: Bool) {
        guard let d = ISO8601DateFormatter().date(from: ts.key_expiry) else { return ("Does not expire", false) }
        return (d.formatted(date: .abbreviated, time: .omitted), d.timeIntervalSinceNow < 14 * 86400)
    }

    var body: some View {
        Form {
            Section("Address") {
                Toggle("Publish on Tailscale", isOn: $draft.publish)
                TextField("Host name", text: $draft.hostname).disabled(!draft.publish)
                if draft.hostname != model.config?.hostname {
                    Note("A new address needs up to half a minute for its certificate. The first try may fail.")
                }
                if !ts.url.isEmpty {
                    LabeledContent("Address") {
                        HStack {
                            Text(ts.url).textSelection(.enabled)
                            Button("Copy") { copyText(ts.url) }
                        }
                    }
                    if draft.hostname != "" && !ts.name.hasPrefix(draft.hostname + ".") {
                        Note("Tailscale gave this Mac a different name, or the change is not saved yet.")
                    }
                }
            }
            Section("Login") {
                LabeledContent("State", value: stateText)
                if !ts.login.isEmpty { LabeledContent("Account", value: ts.login) }
                if ts.state == "running" {
                    LabeledContent("Login expires") {
                        Text(expiry.text).foregroundStyle(expiry.soon ? Color.red : Color.primary)
                    }
                    if !ts.key_expiry.isEmpty {
                        HStack {
                            Note("To keep it, turn on Disable key expiry for this machine.")
                            Spacer()
                            Button("Admin Console") { NSWorkspace.shared.open(URL(string: "https://login.tailscale.com/admin/machines")!) }
                        }
                    }
                    HStack {
                        Spacer()
                        Button("Log Out…") {
                            if confirm("Log out of Tailscale?", "The address stops working until you connect again at this Mac.", "Log Out") { Task { await model.post("/tailscale/logout") } }
                        }
                    }
                } else if ts.state == "needs-login" {
                    HStack {
                        Note("Opens the Tailscale login page. Sign in there to approve this Mac's address.")
                        Spacer()
                        Button("Connect") { Task { await model.connect() } }.buttonStyle(.borderedProminent)
                    }
                }
                if !ts.error.isEmpty { Label(ts.error, systemImage: "exclamationmark.triangle").foregroundStyle(.red) }
            }
            if !model.legacyURL.isEmpty {
                Section("Old address") {
                    Note("\(model.legacyURL) also leads to voxl, through the Tailscale app. It skips the controls here.")
                    Button("Remove…") {
                        if confirm("Remove the old address?", "\(model.legacyURL) stops working.", "Remove") {
                            Task { await model.post("/legacy/remove"); await model.loadLegacy() }
                        }
                    }
                }
            }
        }
        .formStyle(.grouped)
    }
}

struct PermissionsTab: View {
    @ObservedObject var model: Model
    var body: some View {
        Form {
            Section("What voxl reported at its last start") {
                row("Screen Recording", model.state?.screen_permission, "Privacy_ScreenCapture")
                row("Accessibility", model.state?.input_permission, "Privacy_Accessibility")
            }
            Note("Allow voxl in both lists, then restart voxl. macOS asks again after voxl is rebuilt.")
        }
        .formStyle(.grouped)
    }

    private func row(_ name: String, _ v: String?, _ pane: String) -> some View {
        LabeledContent(name) {
            HStack {
                switch v {
                case "ok": Label("Allowed", systemImage: "checkmark.circle.fill").foregroundStyle(.green)
                case "missing": Label("Missing", systemImage: "xmark.circle.fill").foregroundStyle(.red)
                default: Text("Unknown").foregroundStyle(.secondary)
                }
                Button("Open Settings") {
                    NSWorkspace.shared.open(URL(string: "x-apple.systempreferences:com.apple.preference.security?\(pane)")!)
                }
            }
        }
    }
}

struct LogsTab: View {
    @ObservedObject var model: Model
    var body: some View {
        Form {
            Section("Last error from voxl") {
                Text(model.state?.last_error.nonEmpty ?? "None").textSelection(.enabled)
            }
            Section("Logs") {
                LabeledContent("voxl") { Button("Open") { Files.openLog(Files.voxlLog) } }
                LabeledContent("Tailscale and control") { Button("Open") { Files.openLog(Files.tsnetLog) } }
            }
            Section("Settings that worked") {
                HStack {
                    Note("Goes back to the voxl and startup settings voxl last ran with.")
                    Spacer()
                    Button("Restore…") {
                        if confirm("Restore the last working settings?", "voxl then needs a restart.", "Restore") {
                            Task { if await model.post("/revert") { await model.loadConfig() } }
                        }
                    }
                }
            }
        }
        .formStyle(.grouped)
    }
}

func copyText(_ s: String) {
    NSPasteboard.general.clearContents()
    NSPasteboard.general.setString(s, forType: .string)
}

extension String { var nonEmpty: String? { isEmpty ? nil : self } }
