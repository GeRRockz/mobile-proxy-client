import SwiftUI
import WebKit

/// Sheet проверки Яндекса: WKWebView со стартовым URL капчи (или паспортом
/// при reason=login / пустом URL). Навигация свободная; детект входа — по
/// cookie Session_id в store WKWebView. «Готово» собирает все cookies
/// yandex-доменов и отправляет их в туннель (POST /openflux/cookies).
struct OpenFluxAuthSheet: View {
    let carrier: String
    let startURL: URL
    /// User-Agent из status.captcha: SmartCaptcha-кука привязана к UA ядра —
    /// WebView должен ходить с тем же (nil — системный дефолт)
    let ua: String?
    /// id сервера — ключ для pending-cookies при недоступном туннеле
    let serverID: UUID

    @Environment(\.dismiss) private var dismiss
    @State private var cookieString = ""
    @State private var hasSession = false
    @State private var submitting = false
    @State private var result: OpenFluxSubmitResult?
    /// Расширение недоступно — cookies сохранены до следующего подключения
    @State private var savedForLater = false
    /// Подтверждение отправки при пустых cookies («Отправить всё равно»/«Отмена»)
    @State private var confirmEmptySubmit = false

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
            YandexWebView(url: startURL, ua: ua) { cookies, hasSession in
                self.cookieString = cookies
                self.hasSession = hasSession
            }
        }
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
                Text("Cookies применены — носитель \(result.carrier ?? carrier) разблокирован")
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
                .foregroundStyle(Theme.accent)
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
        if cookieString.isEmpty {
            confirmEmptySubmit = true
        } else {
            submit()
        }
    }

    private func submit() {
        guard !submitting else { return }
        submitting = true
        Task {
            let submitted = await OpenFluxStatusClient.submitCookies(carrier: carrier, cookie: cookieString)
            submitting = false
            if submitted == nil {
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
    let onUpdate: (String, Bool) -> Void

    func makeCoordinator() -> Coordinator {
        Coordinator(onUpdate: onUpdate)
    }

    func makeUIView(context: Context) -> WKWebView {
        let web = WKWebView()
        if let ua, !ua.isEmpty {
            web.customUserAgent = ua
        }
        web.navigationDelegate = context.coordinator
        context.coordinator.observe(store: web.configuration.websiteDataStore.httpCookieStore)
        web.load(URLRequest(url: url))
        return web
    }

    func updateUIView(_ uiView: WKWebView, context: Context) {}

    final class Coordinator: NSObject, WKNavigationDelegate, WKHTTPCookieStoreObserver {
        let onUpdate: (String, Bool) -> Void
        private var cookieStore: WKHTTPCookieStore?

        init(onUpdate: @escaping (String, Bool) -> Void) {
            self.onUpdate = onUpdate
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
                .filter { $0.element.domain.hasSuffix("yandex.ru") }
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
