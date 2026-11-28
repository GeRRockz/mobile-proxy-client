@preconcurrency import NetworkExtension
import SwiftUI

@main struct NETestApp: App {
    var body: some Scene {
        WindowGroup {
            RootView()
        }
    }
}

// MARK: - Модель

func statusText(_ s: NEVPNStatus) -> String {
    switch s {
    case .invalid: return "Недоступно"
    case .disconnected: return "Отключено"
    case .connecting: return "Подключение…"
    case .connected: return "Подключено"
    case .reasserting: return "Восстановление…"
    case .disconnecting: return "Отключение…"
    @unknown default: return "unknown (\(s.rawValue))"
    }
}

struct ServerItem: Identifiable {
    let id: UUID
    let name: String
    let configJSON: String
}

struct SavedServer: Codable {
    let name: String
    let json: String
}

struct UnsafeBox<T>: @unchecked Sendable {
    let value: T
}

@MainActor final class VM: ObservableObject {
    @Published var vpnStatus: NEVPNStatus = .invalid
    @Published var servers: [ServerItem] = []
    @Published var selectedID: UUID?
    @Published var subURL = ""
    @Published var loading = false
    @Published var errorText: String?

    private var manager: NETunnelProviderManager?

    var selectedServer: ServerItem? {
        servers.first { $0.id == selectedID }
    }

    var isConnected: Bool { vpnStatus == .connected }
    var isTransitioning: Bool {
        vpnStatus == .connecting || vpnStatus == .disconnecting || vpnStatus == .reasserting
    }

    init() {
        subURL = UserDefaults.standard.string(forKey: "subURL") ?? ""
        if let data = UserDefaults.standard.data(forKey: "servers"),
           let saved = try? JSONDecoder().decode([SavedServer].self, from: data) {
            servers = saved.map { ServerItem(id: UUID(), name: $0.name, configJSON: $0.json) }
            if let savedSel = UserDefaults.standard.string(forKey: "selectedServer") {
                selectedID = servers.first { $0.name == savedSel }?.id
            }
            if selectedID == nil { selectedID = servers.first?.id }
        }
        NotificationCenter.default.addObserver(
            forName: .NEVPNStatusDidChange, object: nil, queue: .main
        ) { [weak self] _ in
            Task { @MainActor in self?.refresh() }
        }
        loadManager()
    }

    func refresh() {
        if let mgr = manager {
            vpnStatus = mgr.connection.status
        }
    }

    func loadManager() {
        NETunnelProviderManager.loadAllFromPreferences { [weak self] managers, error in
            let box = UnsafeBox(value: managers?.first)
            let errText = error?.localizedDescription
            Task { @MainActor in
                guard let self else { return }
                if let errText {
                    self.errorText = "load error: \(errText)"
                    return
                }
                self.manager = box.value
                self.refresh()
            }
        }
    }

    func fetchSubscription() {
        guard let url = URL(string: subURL.trimmingCharacters(in: .whitespacesAndNewlines)),
              url.scheme?.hasPrefix("http") == true
        else {
            errorText = "Некорректный URL подписки"
            return
        }
        loading = true
        errorText = nil
        var request = URLRequest(url: url)
        // UA, при котором сервер подписок отдаёт формат XRAY_JSON
        request.setValue("Happ/1.0", forHTTPHeaderField: "User-Agent")
        URLSession.shared.dataTask(with: request) { [weak self] data, _, error in
            Task { @MainActor in
                guard let self else { return }
                self.loading = false
                if let error {
                    self.errorText = "Ошибка загрузки: \(error.localizedDescription)"
                    return
                }
                guard let data else { return }
                self.parseSubscription(data)
            }
        }.resume()
    }

    private func parseSubscription(_ data: Data) {
        guard let array = try? JSONSerialization.jsonObject(with: data) as? [[String: Any]] else {
            errorText = "Ответ не является XRAY_JSON (массив конфигов)"
            return
        }
        var items: [ServerItem] = []
        for var config in array {
            let name = config["remarks"] as? String ?? "Сервер \(items.count + 1)"
            config["inbounds"] = [[
                "tag": "tun",
                "port": 0,
                "protocol": "tun",
                "settings": ["mtu": 1500, "name": "utun9"],
            ]]
            guard let serialized = try? JSONSerialization.data(withJSONObject: config),
                  let jsonString = String(data: serialized, encoding: .utf8)
            else { continue }
            items.append(ServerItem(id: UUID(), name: name, configJSON: jsonString))
        }
        if items.isEmpty {
            errorText = "В подписке нет конфигов"
            return
        }
        let previousName = selectedServer?.name
        servers = items
        selectedID = items.first { $0.name == previousName }?.id ?? items.first?.id
        UserDefaults.standard.set(subURL, forKey: "subURL")
        let saved = items.map { SavedServer(name: $0.name, json: $0.configJSON) }
        if let data = try? JSONEncoder().encode(saved) {
            UserDefaults.standard.set(data, forKey: "servers")
        }
    }

    func select(_ server: ServerItem) {
        selectedID = server.id
        UserDefaults.standard.set(server.name, forKey: "selectedServer")
    }

    func toggle() {
        if isConnected || isTransitioning {
            manager?.connection.stopVPNTunnel()
            refresh()
        } else {
            start()
        }
    }

    func start() {
        guard let server = selectedServer else {
            errorText = "Выберите сервер"
            return
        }
        let mgr = manager ?? NETunnelProviderManager()
        let proto = NETunnelProviderProtocol()
        proto.providerBundleIdentifier = "dev.netest.app.PacketTunnel"
        proto.serverAddress = server.name
        proto.providerConfiguration = ["config": server.configJSON]
        mgr.protocolConfiguration = proto
        mgr.localizedDescription = "NETest"
        mgr.isEnabled = true

        let box = UnsafeBox(value: mgr)
        mgr.saveToPreferences { [weak self] error in
            let errText = error?.localizedDescription
            Task { @MainActor in
                guard let self else { return }
                if let errText {
                    self.errorText = "save error: \(errText)"
                    return
                }
                box.value.loadFromPreferences { _ in
                    Task { @MainActor in
                        do {
                            try box.value.connection.startVPNTunnel()
                            self.manager = box.value
                            self.refresh()
                        } catch {
                            self.errorText = "start error: \(error.localizedDescription)"
                        }
                    }
                }
            }
        }
    }
}

// MARK: - Дизайн-токены

enum Theme {
    static let accent = Color(red: 0.42, green: 0.55, blue: 0.96)
    static let connected = Color(red: 0.25, green: 0.82, blue: 0.45)
    static let disconnected = Color.gray
    static let transitioning = Color.orange
}

// MARK: - Корень

struct RootView: View {
    @StateObject private var vm = VM()

    var body: some View {
        TabView {
            HomeView()
                .tabItem { Label("Главная", systemImage: "power") }
            ServersView()
                .tabItem { Label("Серверы", systemImage: "server.rack") }
            SettingsView()
                .tabItem { Label("Настройки", systemImage: "gearshape") }
        }
        .tint(Theme.accent)
        .environmentObject(vm)
    }
}

// MARK: - Главная

struct HomeView: View {
    @EnvironmentObject private var vm: VM

    private var ringColor: Color {
        if vm.isConnected { return Theme.connected }
        if vm.isTransitioning { return Theme.transitioning }
        return Theme.disconnected
    }

    var body: some View {
        NavigationStack {
            VStack(spacing: 32) {
                Spacer()

                Button { vm.toggle() } label: {
                    ZStack {
                        Circle()
                            .stroke(ringColor.opacity(0.25), lineWidth: 14)
                            .frame(width: 210, height: 210)
                        Circle()
                            .stroke(ringColor, lineWidth: 14)
                            .frame(width: 210, height: 210)
                            .scaleEffect(vm.isTransitioning ? 1.04 : 1.0)
                            .animation(
                                vm.isTransitioning
                                    ? .easeInOut(duration: 0.8).repeatForever(autoreverses: true)
                                    : .default,
                                value: vm.isTransitioning
                            )
                        Image(systemName: "power")
                            .font(.system(size: 64, weight: .medium))
                            .foregroundStyle(ringColor)
                    }
                }
                .buttonStyle(.plain)
                .disabled(vm.selectedServer == nil && !vm.isConnected)

                Text(statusText(vm.vpnStatus))
                    .font(.title3.weight(.semibold))
                    .foregroundStyle(ringColor)

                if let server = vm.selectedServer {
                    HStack(spacing: 8) {
                        Image(systemName: "server.rack")
                        Text(server.name)
                    }
                    .font(.subheadline)
                    .foregroundStyle(.secondary)
                    .padding(.horizontal, 16)
                    .padding(.vertical, 8)
                    .background(.quaternary, in: Capsule())
                } else {
                    Text("Добавьте подписку на вкладке «Серверы»")
                        .font(.subheadline)
                        .foregroundStyle(.secondary)
                }

                if let err = vm.errorText {
                    Text(err)
                        .font(.footnote)
                        .foregroundStyle(.red)
                        .multilineTextAlignment(.center)
                        .padding(.horizontal)
                }

                Spacer()
                Spacer()
            }
            .navigationTitle("VPN")
        }
    }
}

// MARK: - Серверы

struct ServersView: View {
    @EnvironmentObject private var vm: VM

    var body: some View {
        NavigationStack {
            List {
                Section("Подписка") {
                    TextField("https://…", text: $vm.subURL)
                        .keyboardType(.URL)
                        .autocapitalization(.none)
                        .disableAutocorrection(true)
                        .font(.system(.footnote, design: .monospaced))
                        .submitLabel(.done)
                    Button(vm.loading ? "Загрузка…" : "Обновить серверы") {
                        vm.fetchSubscription()
                    }
                    .disabled(vm.loading || vm.subURL.isEmpty)
                    if let err = vm.errorText {
                        Text(err).foregroundStyle(.red).font(.footnote)
                    }
                }
                if !vm.servers.isEmpty {
                    Section("Серверы (\(vm.servers.count))") {
                        ForEach(vm.servers) { server in
                            Button {
                                vm.select(server)
                            } label: {
                                HStack {
                                    Text(server.name)
                                        .foregroundStyle(.primary)
                                    Spacer()
                                    if server.id == vm.selectedID {
                                        Image(systemName: "checkmark.circle.fill")
                                            .foregroundStyle(Theme.accent)
                                    }
                                }
                            }
                        }
                    }
                }
            }
            .scrollDismissesKeyboard(.interactively)
            .navigationTitle("Серверы")
            .toolbar {
                ToolbarItemGroup(placement: .keyboard) {
                    Spacer()
                    Button("Готово") {
                        UIApplication.shared.sendAction(
                            #selector(UIResponder.resignFirstResponder),
                            to: nil, from: nil, for: nil
                        )
                    }
                }
            }
        }
    }
}

// MARK: - Настройки

struct SettingsView: View {
    var body: some View {
        NavigationStack {
            List {
                Section("О приложении") {
                    LabeledContent("Версия", value: "0.1 (прототип)")
                    LabeledContent("Ядро", value: "Xray-core")
                }
                Section("Скоро") {
                    Text("Правила маршрутизации")
                        .foregroundStyle(.secondary)
                    Text("Автовыбор и health-check")
                        .foregroundStyle(.secondary)
                    Text("Настройки DNS")
                        .foregroundStyle(.secondary)
                }
            }
            .navigationTitle("Настройки")
        }
    }
}
