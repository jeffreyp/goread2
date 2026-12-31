import SwiftUI

/// Theme, accent color, text size, list density, reading preferences, and
/// the app icon's badge.
/// Everything here is kept on the device, so it works offline and signed
/// out. Pushed from the settings sheet on iOS, and a tab of the Settings
/// window on macOS.
struct AppearanceSettingsView: View {
    @AppStorage(PreferenceKey.theme) private var theme = ThemeChoice.system
    @AppStorage(PreferenceKey.accent) private var accent = AccentChoice.blue
    @AppStorage(PreferenceKey.density) private var density = ListDensity.comfortable
    @AppStorage(PreferenceKey.showsImages) private var showsImages = true
    @AppStorage(PreferenceKey.marksReadOnScroll) private var marksReadOnScroll = false
    @AppStorage(PreferenceKey.showsUnreadBadge) private var showsUnreadBadge = true
    @AppStorage(ReaderTextSize.storageKey) private var textSize = ReaderTextSize.standard

    var body: some View {
        Form {
            Section {
                HStack {
                    // A segmented picker drops its label on iOS.
                    Text("Theme")
                        .accessibilityHidden(true)
                    Spacer()
                    Picker("Theme", selection: $theme) {
                        ForEach(ThemeChoice.allCases) { Text($0.label).tag($0) }
                    }
                    .pickerStyle(.segmented)
                    .labelsHidden()
                    .fixedSize()
                }
                accentPicker
                Picker("List Density", selection: $density) {
                    ForEach(ListDensity.allCases) { Text($0.label).tag($0) }
                }
            } footer: {
                Text("Compact lists leave out article previews and feed update times.")
            }

            Section("Article Text Size") {
                Slider(value: textSizeStep, in: 0...Double(ReaderTextSize.steps.count - 1), step: 1) {
                    Text("Text Size")
                } minimumValueLabel: {
                    Text("A").font(.footnote).accessibilityHidden(true)
                } maximumValueLabel: {
                    Text("A").font(.title2).accessibilityHidden(true)
                }
                .accessibilityValue(textSize.percentage)
                LabeledContent("Size", value: textSize.percentage)
                    .accessibilityHidden(true)
            }

            Section {
                Toggle("Show Article Images", isOn: $showsImages)
                Toggle("Mark as Read on Scroll", isOn: $marksReadOnScroll)
            } header: {
                Text("Reading")
            } footer: {
                Text("Mark as Read on Scroll marks articles read as they leave the top of the list.")
            }

            Section {
                Toggle("Show Unread Badge", isOn: $showsUnreadBadge)
                    .onChange(of: showsUnreadBadge) { _ in UnreadBadge.shared.preferenceChanged() }
            } header: {
                Text("App Icon")
            } footer: {
                #if os(iOS)
                Text("Shows the number of unread articles from the last 90 days. Badges must also be allowed for GoRead2 in the system's notification settings.")
                #else
                Text("Shows the number of unread articles from the last 90 days on the Dock icon.")
                #endif
            }
        }
        .navigationTitle("Appearance")
        .inlineNavigationTitle()
    }

    private var textSizeStep: Binding<Double> {
        Binding(
            get: { Double(ReaderTextSize.steps.firstIndex(of: textSize.rawValue) ?? 0) },
            set: { textSize = ReaderTextSize(rawValue: ReaderTextSize.steps[Int($0.rounded())]) ?? .standard }
        )
    }

    private var accentPicker: some View {
        // Not LabeledContent, which reads the swatches as one element.
        HStack {
            Text("Accent Color")
                .accessibilityHidden(true)
            Spacer()
            HStack(spacing: 0) {
                ForEach(AccentChoice.allCases) { choice in
                    Button {
                        accent = choice
                    } label: {
                        Circle()
                            .fill(choice.swatch)
                            .frame(width: 24, height: 24)
                            .overlay {
                                if choice == accent {
                                    Circle()
                                        .strokeBorder(choice.swatch, lineWidth: 2)
                                        .padding(-4)
                                }
                            }
                            .frame(width: 38, height: 44)
                            .contentShape(Rectangle())
                    }
                    .buttonStyle(.plain)
                    .accessibilityLabel(choice.label)
                    .accessibilityAddTraits(choice == accent ? .isSelected : [])
                }
            }
            .accessibilityElement(children: .contain)
            .accessibilityLabel("Accent Color")
        }
    }
}

#Preview {
    NavigationStack { AppearanceSettingsView() }
}
