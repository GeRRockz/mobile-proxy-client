import Network
import SwiftUI
import WebKit

/// Sheet проверки Яндекса: WKWebView со стартовым URL капчи (или паспортом
/// при reason=login / пустом URL). Навигация свободная; детект входа — по
/// cookie Session_id в store WKWebView. «Готово» собирает все cookies
/// yandex-доменов и отправляет их в туннель (POST /openflux/cookies).
struct OpenFluxAuthSheet: View {
    @EnvironmentObject private var theme: ThemeSettings
    @EnvironmentObject private var vm: VM
    let carrier: String
    let startURL: URL
    /// User-Agent из status.captcha: SmartCaptcha-кука привязана к UA ядра —
    /// WebView должен ходить с тем же (nil — системный дефолт)
    let ua: String?
    /// id сервера — ключ для pending-cookies при недоступном туннеле
    let serverID: UUID
    /// HTTP-прокси через туннель (host:port) для scope=exit: Яндекс должен
    /// видеть IP ноды, иначе куки не подойдут; nil — ходим напрямую
    let proxy: String?
    /// scope капчи: "exit" — проверка нужна серверу, "local"/nil — локально
    let scope: String?
    let exitRequest: String?

    @Environment(\.dismiss) private var dismiss
    @State private var cookieString = ""
    @State private var hasSession = false
    @State private var submitting = false
    @State private var result: OpenFluxSubmitResult?
    /// Расширение недоступно — cookies сохранены до следующего подключения
    @State private var savedForLater = false
    /// Подтверждение отправки при пустых cookies («Отправить всё равно»/«Отмена»)
    @State private var confirmEmptySubmit = false
    @State private var confirmExitSubmit = false
    /// Навигация WebView: загрузка идёт / последняя ошибка загрузки
    @State private var loading = false
    @State private var loadError: String?
    @State private var reloadToken = 0

    var body: some View {
        NavigationStack {
            Group {
                if savedForLater {
                    savedView
                } else if let result {
                    resultView(result)
                } else if submitting {
                    VStack(spacing: 12) {
                        ProgressView()
                        Text("Передача cookies в туннель…")
                            .foregroundStyle(.secondary)
                    }
                    .padding(.vertical, 120)
                } else {
                    webContent
                }
            }
            .navigationTitle("Проверка Яндекса")
            .navigationBarTitleDisplayMode(.inline)
            .toolbar {
                ToolbarItem(placement: .cancellationAction) {
                    Button("Отмена") { dismiss() }
                        .disabled(submitting)
                }
                ToolbarItem(placement: .confirmationAction) {
                    Button("Готово") { finish() }
                        .disabled(submitting)
                }
            }
            .confirmationDialog(
                "cookies не найдены, вход не выполнен?",
                isPresented: $confirmEmptySubmit,
                titleVisibility: .visible
            ) {
                Button("Отправить всё равно") { submit() }
                Button("Отмена", role: .cancel) {}
            }
            .confirmationDialog("Передать сессионные cookies Яндекса выходной ноде?", isPresented: $confirmExitSubmit, titleVisibility: .visible) {
                Button("Передать cookies ноде") { submit() }
                Button("Отмена", role: .cancel) {}
            }
        }
    }

    private var webContent: some View {
        VStack(spacing: 0) {
            if hasSession {
                HStack(spacing: 8) {
                    Image(systemName: "checkmark.circle.fill")
                        .foregroundStyle(Theme.connected)
                    Text("Вход выполнен — можно завершать")
                }
                .font(.footnote)
                .frame(maxWidth: .infinity)
                .padding(.vertical, 8)
                .background(Theme.connected.opacity(0.12))
            } else {
                Text("Пройдите капчу или войдите в аккаунт — cookies передадутся кнопкой «Готово»")
                    .font(.caption2)
                    .foregroundStyle(.secondary)
                    .frame(maxWidth: .infinity)
                    .padding(.vertical, 6)
            }
            if scope == "exit" {
                if let proxy, !proxy.isEmpty {
                    Text("Проверка идёт через сервер — куки будут привязаны к нему")
                        .font(.caption2)
                        .foregroundStyle(.secondary)
                        .frame(maxWidth: .infinity)
                        .padding(.bottom, 4)
                } else {
                    Text("Прокси через сервер недоступен — куки могут не подойти ноде")
                        .font(.caption2)
                        .foregroundStyle(.orange)
                        .frame(maxWidth: .infinity)
                        .padding(.bottom, 4)
                }
            }
            ZStack {
                YandexWebView(
                    url: startURL,
                    ua: ua,
                    proxy: proxy,
                    reloadToken: reloadToken,
                    onUpdate: { cookies, hasSession in
                        self.cookieString = cookies
                        self.hasSession = hasSession
                    },
                    onState: { loading, error in
                        self.loading = loading
                        self.loadError = error
                    }
                )
                if loading, loadError == nil {
                    ProgressView()
                        .padding(12)
                        .background(.regularMaterial, in: RoundedRectangle(cornerRadius: 8))
                        .frame(maxWidth: .infinity, maxHeight: .infinity, alignment: .top)
                        .padding(.top, 8)
                }
                if let loadError {
                    loadErrorOverlay(loadError)
                }
            }
        }
    }

    private func loadErrorOverlay(_ message: String) -> some View {
        VStack(spacing: 12) {
            Image(systemName: "wifi.exclamationmark")
                .font(.system(size: 32))
                .foregroundStyle(.secondary)
            Text("Не удалось загрузить страницу: \(message)")
                .font(.subheadline)
                .foregroundStyle(.secondary)
                .multilineTextAlignment(.center)
            Button {
                loadError = nil
                reloadToken += 1
            } label: {
                Label("Повторить", systemImage: "arrow.clockwise")
            }
            .buttonStyle(.borderedProminent)
        }
        .padding(24)
        .frame(maxWidth: .infinity, maxHeight: .infinity)
        .background(.regularMaterial)
    }

    private func resultView(_ result: OpenFluxSubmitResult) -> some View {
        VStack(spacing: 16) {
            if let error = result.error, !error.isEmpty {
                Image(systemName: "exclamationmark.triangle.fill")
                    .font(.system(size: 40))
                    .foregroundStyle(.red)
                Text(error)
                    .font(.subheadline)
                    .foregroundStyle(.red)
                    .multilineTextAlignment(.center)
            } else if result.restart == true {
                Image(systemName: "arrow.triangle.2.circlepath")
                    .font(.system(size: 40))
                    .foregroundStyle(Theme.transitioning)
                Text("Cookies применены. Адаптер был остановлен — идёт перезапуск туннеля, статус обновится автоматически")
                    .font(.subheadline)
                    .multilineTextAlignment(.center)
            } else {
                Image(systemName: "checkmark.circle.fill")
                    .font(.system(size: 40))
                    .foregroundStyle(Theme.connected)
                Text(scope == "exit"
                    ? "Cookies приняты для передачи выходной ноде"
                    : "Cookies применены — носитель \(result.carrier ?? carrier) разблокирован")
                    .font(.subheadline)
                    .multilineTextAlignment(.center)
            }
            Button("Закрыть") { dismiss() }
                .buttonStyle(.borderedProminent)
        }
        .padding(32)
    }

    /// Транспорт не прошёл (расширение недоступно, не 400): cookies уходит
    /// в pending — их вольёт в обёртку следующий старт туннеля
    private var savedView: some View {
        VStack(spacing: 16) {
            Image(systemName: "tray.and.arrow.down.fill")
                .font(.system(size: 40))
                .foregroundStyle(theme.accentColor)
            Text("Cookies сохранены — они будут переданы туннелю при следующем подключении")
                .font(.subheadline)
                .multilineTextAlignment(.center)
            Button("Закрыть") { dismiss() }
                .buttonStyle(.borderedProminent)
        }
        .padding(32)
    }

    /// «Готово»: при пустых cookies — подтверждение, иначе сразу отправка
    private func finish() {
        guard !submitting else { return }
        if scope == "exit" {
            guard let exitRequest, !exitRequest.isEmpty, !cookieString.isEmpty else {
                result = OpenFluxSubmitResult(error: "Для передачи ноде нужен действующий запрос и сессионные cookies")
                return
            }
            confirmExitSubmit = true
        } else if cookieString.isEmpty {
            confirmEmptySubmit = true
        } else {
            submit()
        }
    }

    private func submit() {
        guard !submitting else { return }
        guard vm.activeOpenFluxServerID == serverID else {
            result = OpenFluxSubmitResult(error: "Активный профиль OpenFlux изменился")
            return
        }
        submitting = true
        Task {
            let submitted = await OpenFluxStatusClient.submitCookies(
                carrier: carrier, cookie: cookieString, serverID: serverID, exitRequest: scope == "exit" ? exitRequest : nil
            )
            submitting = false
            if submitted == nil {
                guard scope != "exit" else {
                    result = OpenFluxSubmitResult(error: "Нода недоступна. Повторите проверку после подключения")
                    return
                }
                OpenFluxPendingCookies.save(serverID: serverID, carrier: carrier, cookie: cookieString)
                savedForLater = true
            } else {
                result = submitted
            }
        }
    }
}

/// WKWebView + наблюдение cookie store: на каждое изменение cookies отдаёт
/// склеенную строку yandex-доменов и признак входа (Session_id).
private struct YandexWebView: UIViewRepresentable {
    let url: URL
    let ua: String?
    /// HTTP-прокси host:port через туннель (scope=exit); nil — напрямую
    let proxy: String?
    /// Бампается для reload тем же URL (после ошибки загрузки)
    let reloadToken: Int
    let onUpdate: (String, Bool) -> Void
    let onState: (Bool, String?) -> Void

    func makeCoordinator() -> Coordinator {
        Coordinator(onUpdate: onUpdate, onState: onState)
    }

    func makeUIView(context: Context) -> WKWebView {
        let configuration = WKWebViewConfiguration()
        if let proxy, !proxy.isEmpty, let proxyConfig = Coordinator.proxyConfiguration(proxy) {
            // Non-persistent store с прокси: cookies Яндекса собираются
            // из него же (observe ниже берёт store этого webView)
            let store = WKWebsiteDataStore.nonPersistent()
            store.proxyConfigurations = [proxyConfig]
            configuration.websiteDataStore = store
        }
        let web = WKWebView(frame: .zero, configuration: configuration)
        if let ua, !ua.isEmpty {
            web.customUserAgent = ua
        }
        web.navigationDelegate = context.coordinator
        context.coordinator.observe(store: web.configuration.websiteDataStore.httpCookieStore)
        web.load(URLRequest(url: url))
        return web
    }

    func updateUIView(_ uiView: WKWebView, context: Context) {
        let coordinator = context.coordinator
        if coordinator.appliedReloadToken != reloadToken {
            coordinator.appliedReloadToken = reloadToken
            uiView.load(URLRequest(url: url))
        }
    }

    static func dismantleUIView(_ uiView: WKWebView, coordinator: Coordinator) {
        coordinator.cookieStore?.remove(coordinator)
    }

    final class Coordinator: NSObject, WKNavigationDelegate, WKHTTPCookieStoreObserver {
        let onUpdate: (String, Bool) -> Void
        let onState: (Bool, String?) -> Void
        var cookieStore: WKHTTPCookieStore?
        var appliedReloadToken = 0

        init(
            onUpdate: @escaping (String, Bool) -> Void,
            onState: @escaping (Bool, String?) -> Void
        ) {
            self.onUpdate = onUpdate
            self.onState = onState
        }

        // MARK: Навигация: индикатор загрузки + ошибка страницы

        func webView(
            _ webView: WKWebView,
            decidePolicyFor navigationAction: WKNavigationAction,
            decisionHandler: @escaping (WKNavigationActionPolicy) -> Void
        ) {
            guard let url = navigationAction.request.url,
                  let host = url.host?.lowercased(), !host.isEmpty
            else {
                decisionHandler(.allow)
                return
            }
            if Self.isYandexHost(host) {
                decisionHandler(.allow)
            } else {
                // Внешние домены — в Safari: сессия Яндекса остаётся в WebView
                decisionHandler(.cancel)
                Task { @MainActor in
                    UIApplication.shared.open(url)
                }
            }
        }

        /// Домены проверки Яндекса: *.yandex.ru / *.yandex.net / passport.yandex.*
        static func isYandexHost(_ host: String) -> Bool {
            host == "yandex.ru" || host.hasSuffix(".yandex.ru")
                || host == "yandex.net" || host.hasSuffix(".yandex.net")
                || host.hasPrefix("passport.yandex.")
        }

        func webView(_ webView: WKWebView, didStartProvisionalNavigation navigation: WKNavigation!) {
            emitState(loading: true, error: nil)
        }

        func webView(_ webView: WKWebView, didFinish navigation: WKNavigation!) {
            emitState(loading: false, error: nil)
        }

        func webView(_ webView: WKWebView, didFail navigation: WKNavigation!, withError error: Error) {
            handleFailure(error)
        }

        func webView(_ webView: WKWebView, didFailProvisionalNavigation navigation: WKNavigation!, withError error: Error) {
            handleFailure(error)
        }

        /// URLError.cancelled (новая навигация перебила старую) — не ошибка
        private func handleFailure(_ error: Error) {
            if (error as NSError).code == NSURLErrorCancelled {
                emitState(loading: false, error: nil)
            } else {
                emitState(loading: false, error: error.localizedDescription)
            }
        }

        private func emitState(loading: Bool, error: String?) {
            let onState = self.onState
            Task { @MainActor in
                onState(loading, error)
            }
        }

        // MARK: Cookies

        /// host:port -> HTTP CONNECT-прокси (nil — некорректный адрес)
        static func proxyConfiguration(_ addr: String) -> ProxyConfiguration? {
            let parts = addr.split(separator: ":", maxSplits: 1)
            guard parts.count == 2,
                  let port = UInt16(parts[1]),
                  let port = NWEndpoint.Port(rawValue: port),
                  !parts[0].isEmpty
            else { return nil }
            return ProxyConfiguration(
                httpCONNECTProxy: NWEndpoint.hostPort(host: NWEndpoint.Host(String(parts[0])), port: port)
            )
        }

        func observe(store: WKHTTPCookieStore) {
            cookieStore = store
            store.add(self)
            // Cookies, сохранённые с прошлой сессии: cookiesDidChange для них
            // не приходит — читаем сразу при открытии
            readCookies(store)
        }

        func cookiesDidChange(in cookieStore: WKHTTPCookieStore) {
            guard let store = self.cookieStore else { return }
            readCookies(store)
        }

        private func readCookies(_ store: WKHTTPCookieStore) {
            store.getAllCookies { cookies in
                let (cookieString, hasSession) = Self.yandexCookies(cookies)
                let onUpdate = self.onUpdate
                Task { @MainActor in
                    onUpdate(cookieString, hasSession)
                }
            }
        }

        /// Yandex-cookies одной строкой "n=v; n=v": по каждому name — одна
        /// cookie, более приоритетная; в строке — от более приоритетных к
        /// менее. Приоритет: домен с ведущей точкой (.yandex.ru) важнее
        /// хостового, при равном домене — длинный path, непустое значение.
        private static func yandexCookies(_ cookies: [HTTPCookie]) -> (string: String, hasSession: Bool) {
            func rank(_ cookie: HTTPCookie) -> (Int, Int, Int) {
                (
                    cookie.domain.hasPrefix(".") ? 1 : 0,
                    cookie.path.count,
                    cookie.value.isEmpty ? 0 : 1
                )
            }
            let ranked = cookies
                .enumerated()
                .filter { $0.element.domain == "yandex.ru" || $0.element.domain.hasSuffix(".yandex.ru") }
                .sorted { lhs, rhs in
                    let left = rank(lhs.element), right = rank(rhs.element)
                    return left != right ? left > right : lhs.offset < rhs.offset
                }
            var seen = Set<String>()
            var parts: [String] = []
            var hasSession = false
            for (_, cookie) in ranked {
                guard seen.insert(cookie.name).inserted else { continue }
                parts.append("\(cookie.name)=\(cookie.value)")
                if cookie.name == "Session_id" { hasSession = true }
            }
            return (parts.joined(separator: "; "), hasSession)
        }
    }
}
