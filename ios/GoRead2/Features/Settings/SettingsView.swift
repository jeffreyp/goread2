import SwiftUI
import UniformTypeIdentifiers

/// Account management screen: the signed-in user, subscription status with
/// the Stripe customer portal, OPML import/export, the max-articles
/// preference, the data export, account deletion, and sign-out. Appearance
/// settings are a screen of their own.
struct SettingsView: View {
    @EnvironmentObject private var authManager: AuthManager
    @Environment(\.dismiss) private var dismiss
    @StateObject private var viewModel = SettingsViewModel()

    @State private var showingImporter = false
    #if os(macOS)
    /// The Settings window, closed after signing out or deleting the
    /// account from it.
    @State private var settingsWindow = WindowReference()
    #endif

    var body: some View {
        chrome
            .webPage(item: $viewModel.portalItem)
            .fileExport(item: $viewModel.exportedFile) { viewModel.errorMessage = $0 }
            .fileImporter(isPresented: $showingImporter,
                          allowedContentTypes: UTType.opmlImportTypes) { result in
                switch result {
                case .success(let url):
                    Task { await viewModel.importOPML(from: url) }
                case .failure(let error):
                    viewModel.errorMessage = error.localizedDescription
                }
            }
            // One alert carries both outcomes: SwiftUI honours a single
            // alert per view, and the view model raises only one message at
            // a time.
            .sheet(isPresented: $viewModel.showingDeleteAccount) {
                DeleteAccountView(viewModel: viewModel)
            }
            .alert(viewModel.infoMessage != nil ? "OPML Import" : "Error",
                   isPresented: messageBinding) {
                Button("OK", role: .cancel) {}
            } message: {
                Text(viewModel.infoMessage ?? viewModel.errorMessage ?? "")
            }
            .task {
                viewModel.onSessionExpired = { authManager.sessionExpired() }
                viewModel.onAccountDeleted = {
                    authManager.accountDeleted()
                    closeSettingsWindow()
                }
                guard case .signedIn = authManager.state else { return }
                await viewModel.load()
            }
    }

    /// Window chrome around the form. The macOS Settings scene supplies its
    /// own title bar and close button, so the form stands alone at a fixed
    /// size; iOS presents the same form in a sheet, which needs a navigation
    /// bar to carry the Done button.
    @ViewBuilder
    private var chrome: some View {
        #if os(macOS)
        TabView {
            macSettingsBody
                .tabItem { Label("Account", systemImage: "person.crop.circle") }
            AppearanceSettingsView()
                .tabItem { Label("Appearance", systemImage: "paintbrush") }
        }
            .formStyle(.grouped)
            .frame(width: 520, height: 720)
            .background(WindowReader(reference: settingsWindow))
        #else
        NavigationStack {
            loadedForm
                .navigationTitle("Settings")
                .inlineNavigationTitle()
                .toolbar {
                    ToolbarItem(placement: .confirmationAction) {
                        Button("Done") {
                            dismiss()
                        }
                    }
                }
        }
        #endif
    }

    #if os(macOS)
    /// Cmd-, opens Settings whether or not anyone is signed in, so the
    /// signed-out case gets a prompt instead of an authenticated load that
    /// would fail with a 401 alert.
    @ViewBuilder
    private var macSettingsBody: some View {
        if case .signedIn = authManager.state {
            loadedForm
        } else {
            EmptyStateView(systemImage: "person.crop.circle",
                           title: "Not Signed In",
                           message: "Sign in from the main window to manage this account.")
        }
    }
    #endif

    /// After the account is signed out or deleted from here, the Settings
    /// window would only say Not Signed In, while the main window has
    /// already returned to the login screen. Closes it on macOS. The iOS
    /// sheet closes along with the signed-in screens it was raised from.
    private func closeSettingsWindow() {
        #if os(macOS)
        guard let window = settingsWindow.window else { return }
        // The deletion sheet may still be on its way out.
        if let sheet = window.attachedSheet {
            window.endSheet(sheet)
        }
        window.close()
        #endif
    }

    @ViewBuilder
    private var loadedForm: some View {
        if viewModel.hasLoaded {
            settingsForm
        } else {
            ProgressView()
        }
    }

    private var settingsForm: some View {
        Form {
            if let user = viewModel.user {
                accountSection(user)
            }
            if let subscription = viewModel.subscription {
                subscriptionSection(subscription)
            }
            #if os(iOS)
            Section {
                NavigationLink {
                    AppearanceSettingsView()
                } label: {
                    Label("Appearance", systemImage: "paintbrush")
                }
            }
            #endif
            preferencesSection
            opmlSection
            dataSection
            signOutSection
            deleteAccountSection
        }
    }

    // MARK: - Account

    private func accountSection(_ user: CurrentUser) -> some View {
        Section("Account") {
            HStack(spacing: 12) {
                AsyncImage(url: URL(string: user.avatar)) { image in
                    image.resizable().scaledToFill()
                } placeholder: {
                    Image(systemName: "person.crop.circle.fill")
                        .resizable()
                        .foregroundStyle(.secondary)
                }
                .frame(width: 48, height: 48)
                .clipShape(Circle())

                VStack(alignment: .leading, spacing: 2) {
                    Text(user.name)
                        .font(.headline)
                    Text(user.email)
                        .font(.subheadline)
                        .foregroundStyle(.secondary)
                }
            }
            .padding(.vertical, 4)
        }
    }

    // MARK: - Subscription

    private func subscriptionSection(_ subscription: SubscriptionInfo) -> some View {
        Section("Subscription") {
            LabeledContent("Status", value: statusLabel(subscription))

            if subscription.status == "trial" {
                LabeledContent("Trial ends") {
                    Text(trialEndsLabel(subscription))
                }
            }
            if let nextBillingDate = subscription.nextBillingDate {
                LabeledContent("Next billing date",
                               value: nextBillingDate.formatted(date: .abbreviated, time: .omitted))
            }

            LabeledContent("Feeds", value: feedUsageLabel(subscription))

            if viewModel.canManageSubscription {
                Button("Manage Subscription") {
                    Task { await viewModel.openSubscriptionPortal() }
                }
                .disabled(viewModel.isBusy)
            }
        }
    }

    /// Mirrors the status labels of the web app's account page (account.js).
    private func statusLabel(_ subscription: SubscriptionInfo) -> String {
        switch subscription.status {
        case "trial":
            return subscription.trialEndsAt < .now ? "Trial Expired" : "Free Trial"
        case "active": return "GoRead2 Pro"
        case "cancelled": return "Cancelled"
        case "admin": return "Admin + GoRead2 Pro"
        case "admin_trial": return "Admin (Unlimited)"
        case "unlimited": return "Unlimited Access"
        default: return subscription.status.capitalized
        }
    }

    private func trialEndsLabel(_ subscription: SubscriptionInfo) -> String {
        let date = subscription.trialEndsAt.formatted(date: .abbreviated, time: .omitted)
        guard let days = subscription.trialDaysRemaining else { return date }
        return days == 1 ? "\(date) (1 day remaining)" : "\(date) (\(days) days remaining)"
    }

    private func feedUsageLabel(_ subscription: SubscriptionInfo) -> String {
        if subscription.feedLimit < 0 {
            return "\(subscription.currentFeeds)"
        }
        return "\(subscription.currentFeeds) of \(subscription.feedLimit)"
    }

    // MARK: - Preferences

    private var preferencesSection: some View {
        Section {
            HStack {
                Text("Max articles on feed add")
                Spacer()
                TextField("Max", value: $viewModel.maxArticles, format: .number)
                    .numericKeyboard()
                    .multilineTextAlignment(.trailing)
                    .frame(maxWidth: 80)
            }
            if viewModel.maxArticlesEdited {
                Button("Save") {
                    Task { await viewModel.saveMaxArticles() }
                }
            }
        } header: {
            Text("Preferences")
        } footer: {
            Text("Limit the number of articles imported when subscribing to a new feed. Set to 0 for unlimited. Higher numbers may slow down feed addition.")
        }
    }

    // MARK: - OPML

    private var opmlSection: some View {
        Section {
            Button {
                showingImporter = true
            } label: {
                Label("Import OPML", systemImage: "square.and.arrow.down")
            }
            Button {
                Task { await viewModel.exportOPML() }
            } label: {
                Label("Export OPML", systemImage: "square.and.arrow.up")
            }
        } header: {
            Text("Feeds")
        } footer: {
            Text("OPML files carry feed subscriptions between RSS readers.")
        }
        .disabled(viewModel.isBusy)
    }

    // MARK: - Your data

    private var dataSection: some View {
        Section {
            Button {
                Task { await viewModel.exportAccountData() }
            } label: {
                Label("Export All Data", systemImage: "arrow.down.doc")
            }
            .disabled(viewModel.isBusy)
        } header: {
            Text("Your Data")
        } footer: {
            Text("The export is a JSON file of everything GoRead2 stores for this account: profile, subscription details, feeds, read and starred articles, and sign-in sessions.")
        }
    }

    // MARK: - Sign out

    private var signOutSection: some View {
        Section {
            Button("Sign Out", role: .destructive) {
                Task {
                    await authManager.signOut()
                    closeSettingsWindow()
                }
            }
        }
    }

    // MARK: - Delete account

    /// Last on the screen, in its own section, so it is not next to Sign
    /// Out or other everyday actions.
    private var deleteAccountSection: some View {
        Section {
            Button(role: .destructive) {
                viewModel.deleteAccountError = nil
                viewModel.showingDeleteAccount = true
            } label: {
                Label("Delete Account", systemImage: "trash")
            }
        } footer: {
            Text("Deleting the account permanently removes everything GoRead2 stores for it.")
        }
    }

    // MARK: - Helpers

    private var messageBinding: Binding<Bool> {
        Binding(
            get: { viewModel.infoMessage != nil || viewModel.errorMessage != nil },
            set: { presented in
                guard !presented else { return }
                viewModel.infoMessage = nil
                viewModel.errorMessage = nil
            }
        )
    }
}

#Preview {
    SettingsView()
        .environmentObject(AuthManager())
}
