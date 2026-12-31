import SwiftUI

struct CustomRoutingRulesView: View {
    @EnvironmentObject private var vm: VM
    @State private var editing: CustomRoutingRule?
    @State private var showEditor = false

    var body: some View {
        List {
            Section {
                ForEach(vm.routingDNS.customRules) { rule in
                    Button {
                        editing = rule
                        showEditor = true
                    } label: {
                        LabeledContent(rule.value, value: rule.target.title)
                    }
                    .foregroundStyle(.primary)
                }
                .onDelete { vm.routingDNS.customRules.remove(atOffsets: $0) }
                .onMove { vm.routingDNS.customRules.move(fromOffsets: $0, toOffset: $1) }
                Button {
                    editing = nil
                    showEditor = true
                } label: {
                    Label("Добавить правило", systemImage: "plus.circle")
                }
            } footer: {
                Text("Первое совпадение в списке имеет приоритет над правилами выбранного режима. Домены включают поддомены. Изменения действуют с нового подключения.")
            }
        }
        .navigationTitle("Свои правила")
        .toolbar { EditButton() }
        .sheet(isPresented: $showEditor) {
            RoutingRuleEditor(rule: editing)
        }
    }
}

private struct RoutingRuleEditor: View {
    @EnvironmentObject private var vm: VM
    @Environment(\.dismiss) private var dismiss
    @State private var input: String
    @State private var target: CustomRoutingRule.Target
    @State private var error: String?
    let rule: CustomRoutingRule?

    init(rule: CustomRoutingRule?) {
        self.rule = rule
        _input = State(initialValue: rule?.value ?? "")
        _target = State(initialValue: rule?.target ?? .proxy)
    }

    var body: some View {
        NavigationStack {
            Form {
                Section {
                    TextField("Домен, IP или CIDR", text: $input)
                        .keyboardType(.URL)
                        .textInputAutocapitalization(.never)
                        .autocorrectionDisabled()
                        .submitLabel(.done)
                        .onSubmit(save)
                    Picker("Маршрут", selection: $target) {
                        ForEach(CustomRoutingRule.Target.allCases, id: \.self) { target in
                            Text(target.title).tag(target)
                        }
                    }
                } footer: {
                    Text(error ?? "Например, example.com, 192.0.2.1 или 2001:db8::/32")
                        .foregroundStyle(error == nil ? Color.secondary : Color.red)
                }
            }
            .navigationTitle(rule == nil ? "Новое правило" : "Редактирование")
            .navigationBarTitleDisplayMode(.inline)
            .toolbar {
                ToolbarItem(placement: .cancellationAction) { Button("Отмена") { dismiss() } }
                ToolbarItem(placement: .confirmationAction) { Button("Сохранить", action: save) }
            }
        }
    }

    private func save() {
        guard let updated = CustomRoutingRule(id: rule?.id ?? UUID(), input: input, target: target) else {
            error = "Введите домен, IP или CIDR без URL и порта"
            return
        }
        guard !vm.routingDNS.customRules.contains(where: { $0.id != updated.id && $0.value == updated.value }) else {
            error = "Такой адрес уже есть в списке"
            return
        }
        if let index = vm.routingDNS.customRules.firstIndex(where: { $0.id == updated.id }) {
            vm.routingDNS.customRules[index] = updated
        } else {
            vm.routingDNS.customRules.append(updated)
        }
        dismiss()
    }
}
