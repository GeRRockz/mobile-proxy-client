import SwiftUI

/// Экран «Оформление» (переход из настроек): акцент и цвет кольца
/// подключения — пресеты, RGB-слайдеры, HEX-поле, live-превью и сброс.
struct AppearanceSettingsView: View {
    @EnvironmentObject private var theme: ThemeSettings

    var body: some View {
        List {
            Section {
                preview
                ColorEditor(
                    title: "Акцентный цвет",
                    presets: [
                        ColorPreset(name: "Персиковый", rgb: ThemeSettings.defaultAccent),
                        ColorPreset(name: "Мятный", rgb: ColorRGB(r: 0x63, g: 0xE6, b: 0xC2)),
                        ColorPreset(name: "Лавандовый", rgb: ColorRGB(r: 0xC3, g: 0xA6, b: 0xFF)),
                        ColorPreset(name: "Голубой", rgb: ColorRGB(r: 0x6B, g: 0x8C, b: 0xF5)),
                        ColorPreset(name: "Коралловый", rgb: ColorRGB(r: 0xFF, g: 0x8A, b: 0x80)),
                    ],
                    isCustom: theme.accentCustom,
                    rgb: $theme.accent
                )
                ColorEditor(
                    title: "Цвет кольца",
                    presets: [
                        ColorPreset(name: "Персиковый", rgb: ThemeSettings.defaultRing),
                        ColorPreset(name: "Зелёный классический", rgb: ColorRGB(r: 0x40, g: 0xD1, b: 0x73)),
                        ColorPreset(name: "Голубой", rgb: ColorRGB(r: 0x6B, g: 0x8C, b: 0xF5)),
                        ColorPreset(name: "Коралловый", rgb: ColorRGB(r: 0xFF, g: 0x8A, b: 0x80)),
                        ColorPreset(name: "Лавандовый", rgb: ColorRGB(r: 0xC3, g: 0xA6, b: 0xFF)),
                    ],
                    isCustom: theme.ringCustom,
                    rgb: $theme.ring
                )
                Button(role: .destructive) {
                    theme.reset()
                } label: {
                    Label("Сбросить по умолчанию", systemImage: "arrow.counterclockwise")
                }
            } footer: {
                Text("Акцент красит кнопки, табы и выделение; кольцо — индикатор подключения. Цвета состояний (подключение, ошибки) не меняются")
            }
        }
        .navigationTitle("Оформление")
        .navigationBarTitleDisplayMode(.inline)
    }

    /// Live-превью: мини-кольцо с тем же градиентом, кнопка, бейдж протокола
    private var preview: some View {
        HStack(spacing: 20) {
            ZStack {
                Circle()
                    .stroke(theme.ringColor.opacity(0.15), lineWidth: 6)
                    .frame(width: 56, height: 56)
                Circle()
                    .stroke(
                        AngularGradient(
                            colors: [
                                theme.ringColor,
                                theme.ringColor.opacity(0.55),
                                theme.ringColor.opacity(0.12),
                                theme.ringColor,
                            ],
                            center: .center
                        ),
                        lineWidth: 6
                    )
                    .frame(width: 56, height: 56)
                Image(systemName: "power")
                    .font(.system(size: 18, weight: .medium))
                    .foregroundStyle(theme.ringColor)
            }
            .shadow(color: theme.ringColor.opacity(0.45), radius: 8)
            Button("Кнопка") {}
                .buttonStyle(.borderedProminent)
            ProtocolBadge(name: "vless")
            Spacer()
        }
        .padding(.vertical, 2)
    }
}

/// Пресет цвета для экрана «Оформление»
struct ColorPreset: Identifiable {
    let name: String
    let rgb: ColorRGB
    var id: String { name }
}

/// Редактор одного цвета: кружки-пресеты, HEX-поле с валидацией,
/// раскрываемые RGB-слайдеры (0-255). Изменения применяются мгновенно.
struct ColorEditor: View {
    let title: String
    let presets: [ColorPreset]
    let isCustom: Bool
    @Binding var rgb: ColorRGB

    @State private var hexText = ""
    @State private var showRGB = false

    private var hexValid: Bool {
        ColorRGB.parse(hex: hexText) != nil
    }

    var body: some View {
        VStack(alignment: .leading, spacing: 8) {
            HStack {
                Text(title)
                    .font(.subheadline.weight(.medium))
                if isCustom {
                    Text("изменён")
                        .font(.caption2)
                        .foregroundStyle(.secondary)
                }
                Spacer()
                Circle()
                    .fill(rgb.color)
                    .frame(width: 22, height: 22)
                    .overlay(Circle().stroke(.secondary.opacity(0.35), lineWidth: 1))
            }
            HStack(spacing: 12) {
                ForEach(presets) { preset in
                    Button {
                        rgb = preset.rgb
                        hexText = preset.rgb.hex
                    } label: {
                        Circle()
                            .fill(preset.rgb.color)
                            .frame(width: 30, height: 30)
                            .overlay(
                                Circle()
                                    .stroke(
                                        rgb == preset.rgb ? Color.primary : Color.clear,
                                        lineWidth: 2
                                    )
                                    .padding(-3)
                            )
                    }
                    .buttonStyle(.plain)
                    .accessibilityLabel(preset.name)
                }
                Spacer()
            }
            HStack(spacing: 8) {
                Text("HEX")
                    .font(.caption)
                    .foregroundStyle(.secondary)
                TextField("#RRGGBB", text: $hexText)
                    .font(.system(.footnote, design: .monospaced))
                    .autocorrectionDisabled(true)
                    .textInputAutocapitalization(.characters)
                    .foregroundStyle(hexValid ? Color.primary : Color.red)
                    .onChange(of: hexText) { _, new in
                        if let parsed = ColorRGB.parse(hex: new) {
                            rgb = parsed
                        }
                    }
                    .onAppear { hexText = rgb.hex }
            }
            DisclosureGroup("RGB-компоненты", isExpanded: $showRGB) {
                VStack(spacing: 6) {
                    rgbSlider("R", value: Binding(
                        get: { Double(rgb.r) },
                        set: { rgb.r = Int($0.rounded()) }
                    ))
                    rgbSlider("G", value: Binding(
                        get: { Double(rgb.g) },
                        set: { rgb.g = Int($0.rounded()) }
                    ))
                    rgbSlider("B", value: Binding(
                        get: { Double(rgb.b) },
                        set: { rgb.b = Int($0.rounded()) }
                    ))
                }
                .padding(.vertical, 2)
            }
        }
        .padding(.vertical, 2)
        .onChange(of: rgb) { _, new in
            if ColorRGB.parse(hex: hexText) != new {
                hexText = new.hex
            }
        }
    }

    private func rgbSlider(_ label: String, value: Binding<Double>) -> some View {
        HStack(spacing: 8) {
            Text(label)
                .font(.caption.monospaced())
                .foregroundStyle(.secondary)
                .frame(width: 14, alignment: .leading)
            Slider(value: value, in: 0...255, step: 1)
            Text("\(Int(value.wrappedValue))")
                .font(.system(.caption, design: .monospaced))
                .monospacedDigit()
                .foregroundStyle(.secondary)
                .frame(width: 34, alignment: .trailing)
        }
    }
}
