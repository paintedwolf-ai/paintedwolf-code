import { afterEach, describe, expect, it, vi } from "vitest";
import type { LycaonClient } from "./client.ts";
import { createLycaonClient } from "./client-impl.ts";
import { assertOperationQuery, assertOperationRequest } from "./operation-contract.ts";
import { OperationContractError } from "./operation-contract-error.ts";
import { API_OPERATIONS } from "./operations.generated.ts";

type OperationId = keyof typeof API_OPERATIONS;
type ClientMethod = keyof LycaonClient;
type ClientInvocation = (client: LycaonClient) => Promise<unknown>;

const empty = <T>(): T => ({}) as T;
const opBody = <T>(): T => ({ operation_id: "op-1" }) as T;
const blob = () => new Blob(["x"], { type: "application/octet-stream" });
const signal = () => new AbortController().signal;

/** Operations where a single client method intentionally issues a prerequisite call first. */
const multiRequestOperations: Partial<Record<ClientMethod, readonly OperationId[]>> = {
  restoreBackup: ["getBackupCapabilities", "restoreBackup"],
};

/**
 * Exhaustive typed invocation table covering every method on LycaonClient.
 * Adding a method to LycaonClient without adding an entry here fails typecheck
 * and the runtime Object.keys parity assertion below.
 */
const clientInvocations: Record<ClientMethod, ClientInvocation> = {
  // BriefingsClient
  requestBriefing: (c) => c.requestBriefing("p1", empty()),
  getBriefingRecord: (c) => c.getBriefingRecord("p1", "rec1"),

  // DocumentsClient
  replaceEditorDocumentRetention: (c) => c.replaceEditorDocumentRetention("p1", "client1", ["doc1"]),
  replaceProjectView: (c) => c.replaceProjectView("p1", empty()),
  readEditorDocumentStatuses: (c) => c.readEditorDocumentStatuses("p1", ["doc1"]),
  openEditorDocument: (c) => c.openEditorDocument("p1", empty()),
  replaceEditorDocument: (c) => c.replaceEditorDocument("p1", "doc1", empty()),
  submitEditorDocumentUpdate: (c) => c.submitEditorDocumentUpdate("p1", "doc1", empty()),
  publishEditorDocumentPresence: (c) => c.publishEditorDocumentPresence("p1", "doc1", empty()),
  listEditorDocumentChanges: (c) => c.listEditorDocumentChanges("p1", "doc1"),
  revertEditorDocumentChange: (c) => c.revertEditorDocumentChange("p1", "doc1", "chg1", empty()),
  createEditorDocumentSnapshot: (c) => c.createEditorDocumentSnapshot("p1", "doc1", empty()),
  resolveEditorDocumentConflict: (c) => c.resolveEditorDocumentConflict("p1", "doc1", empty()),
  syncEditorDocument: (c) => c.syncEditorDocument("p1", "doc1", empty()),
  leaveEditorDocument: (c) => c.leaveEditorDocument("p1", "doc1", empty()),
  discardEditorDocument: (c) => c.discardEditorDocument("p1", "doc1", empty()),
  reloadEditorDocument: (c) => c.reloadEditorDocument("p1", "doc1", empty()),
  observeEditorDocument: (c) => c.observeEditorDocument("p1", "doc1", empty()),
  saveEditorDocument: (c) => c.saveEditorDocument("p1", "doc1", empty()),
  previewEditorSecretMark: (c) => c.previewEditorSecretMark("p1", "doc1", empty()),
  markEditorSecret: (c) => c.markEditorSecret("p1", "doc1", empty()),

  // ExtensionsClient
  getContributions: (c) => c.getContributions(),
  invokeProjectCommand: (c) => c.invokeProjectCommand("p1", "cmd1", empty()),
  invokeSessionCommand: (c) => c.invokeSessionCommand("s1", "cmd1", empty()),
  resolveContributionChoices: (c) => c.resolveContributionChoices("p1", "cmd1", "step1", empty()),
  searchContributionSource: (c) => c.searchContributionSource("p1", "src1", empty()),
  getExtensionsCatalog: (c) => c.getExtensionsCatalog("p1"),
  getExtensionSuggestions: (c) => c.getExtensionSuggestions("p1"),
  acceptExtensionSuggestions: (c) => c.acceptExtensionSuggestions("p1", empty()),
  getExtensionUnit: (c) => c.getExtensionUnit("unit1", "p1"),
  installExtensionPack: (c) => c.installExtensionPack(empty()),
  deleteExtensionPack: (c) => c.deleteExtensionPack("pack1", "rev1"),
  updateExtensionPack: (c) => c.updateExtensionPack("pack1", empty()),
  applyExtensionPackUpdate: (c) => c.applyExtensionPackUpdate("pack1", empty()),
  getExtensionPackUpdate: (c) => c.getExtensionPackUpdate("pack1"),
  reloadExtensionPack: (c) => c.reloadExtensionPack("pack1", empty()),
  applyExtensionPackProfile: (c) => c.applyExtensionPackProfile("pack1", "default", empty()),
  updateExtensionConfiguration: (c) => c.updateExtensionConfiguration(empty()),
  applyExtensionMetaPack: (c) => c.applyExtensionMetaPack("meta1"),
  updateExtensionMetaPack: (c) => c.updateExtensionMetaPack("meta1", empty()),
  installExtensionMetaPack: (c) => c.installExtensionMetaPack(empty()),
  deleteExtensionMetaPack: (c) => c.deleteExtensionMetaPack("meta1", "rev1"),
  updateExtensionUnit: (c) => c.updateExtensionUnit("unit1", empty()),

  // GitClient
  listGitRepos: (c) => c.listGitRepos("p1"),
  listGitWorktrees: (c) => c.listGitWorktrees("p1", "repo1"),
  getGitDiff: (c) => c.getGitDiff("p1", "repo1"),
  listGitStashes: (c) => c.listGitStashes("p1", "repo1"),
  getGitStatus: (c) => c.getGitStatus("p1", "repo1"),
  listGitChanges: (c) => c.listGitChanges("p1", "repo1"),
  listGitBranches: (c) => c.listGitBranches("p1", "repo1"),
  checkoutGit: (c) => c.checkoutGit("p1", "repo1", empty()),
  createGitRepo: (c) => c.createGitRepo("p1", empty()),
  discardGit: (c) => c.discardGit("p1", "repo1"),
  pushGit: (c) => c.pushGit("p1", "repo1"),
  pullGit: (c) => c.pullGit("p1", "repo1"),
  commitGit: (c) => c.commitGit("p1", "repo1", empty()),
  stashGit: (c) => c.stashGit("p1", "repo1", empty()),
  draftGitCommitMessage: (c) => c.draftGitCommitMessage("p1", "repo1"),
  getGitWorktree: (c) => c.getGitWorktree("s1"),
  bindGitWorktree: (c) => c.bindGitWorktree("s1", empty()),
  landGitWorktree: (c) => c.landGitWorktree("s1"),
  deleteGitWorktree: (c) => c.deleteGitWorktree("s1"),

  // HomeStartsClient
  getHomeStartCapabilities: (c) => c.getHomeStartCapabilities(),
  prepareHomeStart: (c) => c.prepareHomeStart(empty(), signal()),
  reserveHomeStart: (c) => c.reserveHomeStart("launch1", empty()),
  getHomeStart: (c) => c.getHomeStart("launch1"),
  stopHomeStart: (c) => c.stopHomeStart("launch1"),
  reissueHomeStartFirstPrompt: (c) => c.reissueHomeStartFirstPrompt("launch1", empty()),

  // HostClient
  getHostResources: (c) => c.getHostResources("p1"),
  refreshHostResources: (c) => c.refreshHostResources(),
  updateHostResource: (c) => c.updateHostResource("res1", empty()),
  getHost: (c) => c.getHost(),
  getPreflight: (c) => c.getPreflight(),
  getAttention: (c) => c.getAttention(),

  // McpClient
  listMcpRecipes: (c) => c.listMcpRecipes("p1"),
  listMcpProviders: (c) => c.listMcpProviders("p1"),
  createMcpProvider: (c) => c.createMcpProvider(empty(), "p1"),
  updateMcpProvider: (c) => c.updateMcpProvider("mcp1", empty(), "p1"),
  deleteMcpProvider: (c) => c.deleteMcpProvider("mcp1", "p1"),
  listMcpProviderTools: (c) => c.listMcpProviderTools("mcp1", "p1"),
  refreshMcpProvider: (c) => c.refreshMcpProvider("mcp1", "p1"),
  startMcpOAuth: (c) => c.startMcpOAuth("mcp1", "p1"),
  cancelMcpOAuth: (c) => c.cancelMcpOAuth("mcp1", empty(), "p1"),
  completeMcpOAuth: (c) => c.completeMcpOAuth("mcp1", empty(), "p1"),
  revokeMcpOAuth: (c) => c.revokeMcpOAuth("mcp1", "p1"),
  checkMcpProviders: (c) => c.checkMcpProviders("p1"),

  // ProjectsClient
  listProjectArtifacts: (c) => c.listProjectArtifacts("p1"),
  deleteProjectArtifact: (c) => c.deleteProjectArtifact("p1", "art1"),
  listProjects: (c) => c.listProjects(),
  createProject: (c) => c.createProject(empty()),
  getProject: (c) => c.getProject("p1"),
  updateProject: (c) => c.updateProject("p1", empty()),
  assessProjectRemoval: (c) => c.assessProjectRemoval("p1"),
  createProjectRemoval: (c) => c.createProjectRemoval("p1", empty()),
  getProjectRemoval: (c) => c.getProjectRemoval("p1", "op1"),
  cancelProjectRemoval: (c) => c.cancelProjectRemoval("p1", "op1"),
  promoteProject: (c) => c.promoteProject("p1", empty()),
  cancelProjectPromotion: (c) => c.cancelProjectPromotion("p1"),
  cloneProject: (c) => c.cloneProject(empty()),
  detectFolder: (c) => c.detectFolder("/tmp/demo"),
  attachProjectRoot: (c) => c.attachProjectRoot("p1", empty()),
  detachProjectRoot: (c) => c.detachProjectRoot("p1", "r1"),
  updateProjectRoot: (c) => c.updateProjectRoot("p1", "r1", empty()),
  getProjectAgentContext: (c) => c.getProjectAgentContext("p1", "r1"),
  listBlueprints: (c) => c.listBlueprints("p1"),
  getBlueprint: (c) => c.getBlueprint("p1", "bp1"),
  createBlueprint: (c) => c.createBlueprint("p1", empty()),
  updateBlueprint: (c) => c.updateBlueprint("p1", "bp1", empty()),
  deleteBlueprint: (c) => c.deleteBlueprint("p1", "bp1"),
  approveBlueprint: (c) => c.approveBlueprint("p1", "bp1", empty()),
  launchBlueprint: (c) => c.launchBlueprint("p1", "bp1"),
  getProjectCostReport: (c) => c.getProjectCostReport("p1"),
  listProjectBackgroundProcesses: (c) => c.listProjectBackgroundProcesses("p1"),
  stopProjectBackgroundProcess: (c) => c.stopProjectBackgroundProcess("p1", "proc1"),

  // SearchClient
  search: (c) => c.search("needle", "p1"),
  previewSearchReplacement: (c) => c.previewSearchReplacement(empty()),
  applySearchReplacement: (c) => c.applySearchReplacement(empty()),
  exportSearchResults: (c) => c.exportSearchResults("needle", "jsonl", "p1"),

  // SecurityClient
  listProjectSecretIgnores: (c) => c.listProjectSecretIgnores("p1"),
  createProjectSecretIgnore: (c) => c.createProjectSecretIgnore("p1", empty()),
  deleteProjectSecretIgnore: (c) => c.deleteProjectSecretIgnore("p1", "entry1", "r1"),
  getSecretIgnoreCandidate: (c) => c.getSecretIgnoreCandidate("p1", "cand1"),
  listProjectManagedSecrets: (c) => c.listProjectManagedSecrets("p1"),
  createProjectManagedSecret: (c) => c.createProjectManagedSecret("p1", empty()),
  updateProjectManagedSecret: (c) => c.updateProjectManagedSecret("p1", "sec1", empty()),
  replaceProjectManagedSecretValue: (c) => c.replaceProjectManagedSecretValue("p1", "sec1", empty()),
  holdProjectManagedSecret: (c) => c.holdProjectManagedSecret("p1", "sec1"),
  listProjectManagedSecretUses: (c) => c.listProjectManagedSecretUses("p1", "sec1"),
  revokeProjectManagedSecret: (c) => c.revokeProjectManagedSecret("p1", "sec1"),
  getSecurityScannersSettings: (c) => c.getSecurityScannersSettings(),
  updateSecurityScannersSettings: (c) => c.updateSecurityScannersSettings(empty()),
  openProjectTrustReview: (c) => c.openProjectTrustReview("p1"),
  getProjectTrust: (c) => c.getProjectTrust("p1"),
  updateProjectTrust: (c) => c.updateProjectTrust("p1", empty()),
  listCodeScans: (c) => c.listCodeScans("p1"),
  getCodeScan: (c) => c.getCodeScan("p1", "scan1"),
  queryCodeScan: (c) => c.queryCodeScan("p1", "scan1"),
  getProjectSecurity: (c) => c.getProjectSecurity("p1"),
  queryProjectFindings: (c) => c.queryProjectFindings("p1"),
  listProjectFindingIgnores: (c) => c.listProjectFindingIgnores("p1"),
  createProjectFindingIgnore: (c) => c.createProjectFindingIgnore("p1", empty()),
  deleteProjectFindingIgnore: (c) => c.deleteProjectFindingIgnore("p1", "entry1"),
  exportProjectFindings: (c) => c.exportProjectFindings("p1", { format: "sarif" } as never),
  startFullScan: (c) => c.startFullScan("p1", empty()),
  exportCodeScanSARIF: (c) => c.exportCodeScanSARIF("p1", "scan1"),
  listScanners: (c) => c.listScanners(),
  listProjectScanners: (c) => c.listProjectScanners("p1"),
  listScannerCatalog: (c) => c.listScannerCatalog(),
  checkScanners: (c) => c.checkScanners(),
  replaceScannerSlot: (c) => c.replaceScannerSlot("sast", "scanner1"),
  createScanner: (c) => c.createScanner(empty()),
  deleteScanner: (c) => c.deleteScanner("scanner1"),
  updateProjectScanner: (c) => c.updateProjectScanner("p1", "scanner1", empty()),
  deleteProjectScanners: (c) => c.deleteProjectScanners("p1"),
  getApprovalsSettings: (c) => c.getApprovalsSettings("p1"),
  updateApprovalsSettings: (c) => c.updateApprovalsSettings(empty(), "p1"),
  getElevatedAccess: (c) => c.getElevatedAccess("s1"),
  getChatVault: (c) => c.getChatVault("s1"),
  lockChatVault: (c) => c.lockChatVault("s1"),
  revokeElevatedAccess: (c) => c.revokeElevatedAccess("s1"),
  listApprovalGrants: (c) => c.listApprovalGrants("s1"),
  listApprovalAsks: (c) => c.listApprovalAsks(7, "p1"),
  createApprovalGrant: (c) => c.createApprovalGrant(empty()),
  resolveSocketGrant: (c) => c.resolveSocketGrant(empty()),
  revokeApprovalGrants: (c) => c.revokeApprovalGrants(empty()),
  listDetectionPacks: (c) => c.listDetectionPacks("p1"),
  updateDetectionPack: (c) => c.updateDetectionPack("pack1", empty()),
  importDetectionPack: (c) => c.importDetectionPack(empty()),
  deleteDetectionPack: (c) => c.deleteDetectionPack("pack1"),

  // SessionsClient
  createSession: (c) => c.createSession(empty()),
  getSessionBootstrap: (c) => c.getSessionBootstrap("s1"),
  getSession: (c) => c.getSession("s1"),
  updateSession: (c) => c.updateSession("s1", empty()),
  deleteSession: (c) => c.deleteSession("s1"),
  listProjectSessions: (c) => c.listProjectSessions("p1"),
  resolveMessageNavigation: (c) => c.resolveMessageNavigation("s1", empty()),
  restoreWorkerWorkspace: (c) => c.restoreWorkerWorkspace("s1", "ws1"),
  getWorkerJobWorkspace: (c) => c.getWorkerJobWorkspace("s1", "job1"),
  listSessionMessages: (c) => c.listSessionMessages("s1"),
  getChatContent: (c) =>
    c.getChatContent("s1", "m1", { field: "content", sha256: "abc" } as never, { offset: 0, limit: 10 }),
  searchChatContent: (c) =>
    c.searchChatContent("s1", "m1", { field: "content", sha256: "abc" } as never, "needle", undefined, false),
  sendPrompt: (c) => c.sendPrompt("s1", empty()),
  createComposerSecret: (c) => c.createComposerSecret("s1", empty()),
  abortSession: (c) => c.abortSession("s1"),
  markSessionSeen: (c) => c.markSessionSeen("s1"),
  previewSessionRewind: (c) => c.previewSessionRewind("s1", empty()),
  rewindSession: (c) => c.rewindSession("s1", empty()),
  streamSession: (c) => c.streamSession("s1"),
  compactSession: (c) => c.compactSession("s1"),
  getSessionContext: (c) => c.getSessionContext("s1"),
  getSessionFindings: (c) => c.getSessionFindings("s1"),
  listDraftVersions: (c) => c.listDraftVersions("s1", "slot1"),
  getSessionProgress: (c) => c.getSessionProgress("s1"),
  getSessionArtifact: (c) => c.getSessionArtifact("s1", "art1"),
  listSessionArtifacts: (c) => c.listSessionArtifacts("s1"),
  listSessionInvocations: (c) => c.listSessionInvocations("s1"),
  getCommandProgramReceipt: (c) => c.getCommandProgramReceipt("s1", "prog1"),
  getCommandReceiptDocument: (c) => c.getCommandReceiptDocument("s1", ["stdout"], { offset: 0, limit: 10 }),
  searchCommandReceiptDocument: (c) =>
    c.searchCommandReceiptDocument("s1", ["stdout"], { revision: "r1", q: "needle", caseSensitive: false, limit: 10 }),
  createSessionArtifact: (c) =>
    c.createSessionArtifact("s1", blob(), {
      pageId: "page1",
      assistantMessageId: "m1",
      toolCallId: "tc1",
      recordedAt: "2026-01-01T00:00:00Z",
      durationMs: 10,
      operationId: "op1",
    }),
  listSessionPreviews: (c) => c.listSessionPreviews("s1"),
  watchPreview: (c) => c.watchPreview("s1", empty()),
  getSessionQueue: (c) => c.getSessionQueue("s1"),
  updateSessionQueue: (c) => c.updateSessionQueue("s1", empty()),
  getCoordinatorContext: (c) => c.getCoordinatorContext("s1"),
  listCheckpoints: (c) => c.listCheckpoints("s1"),
  resolveCheckpoint: (c) => c.resolveCheckpoint("s1", "cp1", empty()),
  stopBackgroundProcess: (c) => c.stopBackgroundProcess("s1", "proc1"),
  uploadAttachment: (c) => c.uploadAttachment("p1", "note.txt", "text/plain", blob()),
  listWorkers: (c) => c.listWorkers("p1", { sessionId: "s1" }),
  getWorkerHistory: (c) => c.getWorkerHistory("p1", { sessionId: "s1", worker: "w1" }),
  cancelWorker: (c) => c.cancelWorker("w1"),
  getBoard: (c) => c.getBoard("p1", "s1"),
  listSessionBackgroundProcesses: (c) => c.listSessionBackgroundProcesses("s1"),
  getSessionBackgroundProcessOutput: (c) => c.getSessionBackgroundProcessOutput("s1", "proc1"),
  getCostSummary: (c) => c.getCostSummary("s1", "p1"),
  exportSessionTranscript: (c) => c.exportSessionTranscript("s1", "md"),

  // SettingsClient
  getFileSummariesSettings: (c) => c.getFileSummariesSettings(),
  updateFileSummariesSettings: (c) => c.updateFileSummariesSettings(empty()),
  getPowerSettings: (c) => c.getPowerSettings(),
  updatePowerSettings: (c) => c.updatePowerSettings(empty()),
  getPricingSettings: (c) => c.getPricingSettings(),
  updatePricingSettings: (c) => c.updatePricingSettings(empty()),
  refreshPricingSource: (c) => c.refreshPricingSource("src1"),
  getTrustSettings: (c) => c.getTrustSettings(),
  updateTrustSettings: (c) => c.updateTrustSettings(empty()),
  getWebResearchProviders: (c) => c.getWebResearchProviders(),
  getWebResearchIndex: (c) => c.getWebResearchIndex(),
  getWebResearchSettings: (c) => c.getWebResearchSettings(),
  updateWebResearchSettings: (c) => c.updateWebResearchSettings(empty()),
  updateWebResearchProvider: (c) => c.updateWebResearchProvider("prov1", empty()),
  replaceWebResearchCredential: (c) => c.replaceWebResearchCredential("prov1", "key1"),
  deleteWebResearchCredential: (c) => c.deleteWebResearchCredential("prov1"),
  testWebResearchProvider: (c) => c.testWebResearchProvider("prov1"),
  listProviders: (c) => c.listProviders(),
  listModelRuleWarnings: (c) => c.listModelRuleWarnings(),
  listProviderKinds: (c) => c.listProviderKinds(),
  createProvider: (c) => c.createProvider(empty()),
  updateProvider: (c) => c.updateProvider("prov1", empty()),
  deleteProvider: (c) => c.deleteProvider("prov1"),
  replaceProviderCredential: (c) => c.replaceProviderCredential("prov1", "key1"),
  deleteProviderCredential: (c) => c.deleteProviderCredential("prov1"),
  testProvider: (c) => c.testProvider("prov1"),
  refreshProviderModels: (c) => c.refreshProviderModels("prov1"),
  getLocalModelStatus: (c) => c.getLocalModelStatus("prov1"),
  selectLocalModel: (c) => c.selectLocalModel("prov1", empty()),
  deleteLocalModel: (c) => c.deleteLocalModel("prov1"),
  cancelLocalModelTransfer: (c) => c.cancelLocalModelTransfer("prov1"),
  loadLocalGeneration: (c) => c.loadLocalGeneration("prov1"),
  repairLocalGeneration: (c) => c.repairLocalGeneration("prov1"),
  getModelPolicySettings: (c) => c.getModelPolicySettings("p1"),
  updateModelPolicySettings: (c) => c.updateModelPolicySettings(empty(), "p1"),
  getLimitsSettings: (c) => c.getLimitsSettings("p1"),
  updateLimitsSettings: (c) => c.updateLimitsSettings(empty(), "p1"),
  getReviewSettings: (c) => c.getReviewSettings("p1"),
  updateReviewSettings: (c) => c.updateReviewSettings(empty(), "p1"),
  deleteReviewSkip: (c) => c.deleteReviewSkip("s1", "p1"),
  getVerifySettings: (c) => c.getVerifySettings("p1"),
  updateVerifySettings: (c) => c.updateVerifySettings(empty(), "p1"),
  dismissVerifySettings: (c) => c.dismissVerifySettings(empty(), "p1"),

  // SourceHistoryClient
  getProjectSourceCommandObservation: (c) => c.getProjectSourceCommandObservation("p1", "s1", "win1", signal()),
  getProjectSourceWalkSummary: (c) => c.getProjectSourceWalkSummary("p1", "s1", ["m1"]),
  getProjectSourceGitReview: (c) => c.getProjectSourceGitReview("p1", "chg1"),
  resolveProjectSourceRevisions: (c) => c.resolveProjectSourceRevisions("p1", "HEAD"),
  getProjectSourceRevisionReview: (c) => c.getProjectSourceRevisionReview("p1", { rootId: "r1", afterCommit: "abc123" }),
  listProjectSourceWalk: (c) => c.listProjectSourceWalk("p1"),
  listProjectSourceVersions: (c) => c.listProjectSourceVersions("p1", { fileId: "f1" }),
  restoreProjectSourceVersion: (c) => c.restoreProjectSourceVersion("p1", "v1", empty(), undefined, { checkoutTarget: "project" }),
  restoreProjectSourceCommitState: (c) => c.restoreProjectSourceCommitState("p1", "abc123", empty(), undefined, { checkoutTarget: "project" }),
  getFileBriefing: (c) => c.getFileBriefing("p1", { path: "a.ts", root_id: "r1", presentation: "current" } as never),
  requestFileBriefing: (c) => c.requestFileBriefing("p1", empty()),
  completeProjectSourcePresentation: (c) => c.completeProjectSourcePresentation("p1", empty()),
  withdrawProjectSourcePresentation: (c) => c.withdrawProjectSourcePresentation("p1", "f1", 1),
  listProjectSourceSeen: (c) => c.listProjectSourceSeen("p1"),
  getProjectSourceStorage: (c) => c.getProjectSourceStorage("p1"),
  listProjectSourcePins: (c) => c.listProjectSourcePins("p1"),
  createProjectSourcePin: (c) => c.createProjectSourcePin("p1"),
  updateProjectSourcePin: (c) => c.updateProjectSourcePin("p1", "pin1", empty()),
  deleteProjectSourcePin: (c) => c.deleteProjectSourcePin("p1", "pin1"),
  getProjectSourceComparison: (c) => c.getProjectSourceComparison("p1", { fileId: "f1", reviewedThroughOrdinal: 1 }),
  getProjectSourceAttribution: (c) => c.getProjectSourceAttribution("p1", { path: "a.ts", rootId: "r1" }),
  getWorkerChanges: (c) => c.getWorkerChanges("w1"),
  getAgentPresence: (c) => c.getAgentPresence("p1"),

  // SourceClient (including all 7 sourceOperation calls)
  getProjectSource: (c) => c.getProjectSource("p1", "a.ts"),
  getProjectSourceFormatSettings: (c) => c.getProjectSourceFormatSettings("p1", "a.ts", "r1"),
  getProjectSourceRaw: (c) => c.getProjectSourceRaw("p1", "a.ts", {}),
  replaceProjectSource: (c) => c.replaceProjectSource("p1", empty(), undefined, { checkoutTarget: "project" }),
  makeProjectSourceEditable: (c) => c.makeProjectSourceEditable("p1", empty(), undefined, { checkoutTarget: "project" }),
  getSourceWorkspace: (c) => c.getSourceWorkspace("p1"),
  openChatLocationFile: (c) => c.openChatLocationFile("p1", "loc1", empty()),
  openOutsideFile: (c) => c.openOutsideFile("p1", empty()),
  updateSourceChatLocation: (c) => c.updateSourceChatLocation("p1", "loc1", empty()),
  createProjectSourceEntry: (c) => c.createProjectSourceEntry("p1", opBody(), undefined, { checkoutTarget: "project" }),
  listSourceOperations: (c) => c.listSourceOperations("p1"),
  getSourceOperation: (c) => c.getSourceOperation("p1", "op1"),
  cancelSourceOperation: (c) => c.cancelSourceOperation("p1", "op1"),
  retrySourceOperation: (c) => c.retrySourceOperation("p1", "op1"),
  getProjectSourceHistory: (c) => c.getProjectSourceHistory("p1"),
  undoProjectSourceHistory: (c) => c.undoProjectSourceHistory("p1", opBody(), undefined, { checkoutTarget: "project" }),
  redoProjectSourceHistory: (c) => c.redoProjectSourceHistory("p1", opBody(), undefined, { checkoutTarget: "project" }),
  renameProjectSource: (c) => c.renameProjectSource("p1", opBody(), undefined, { checkoutTarget: "project" }),
  copyProjectSource: (c) => c.copyProjectSource("p1", opBody(), undefined, { checkoutTarget: "project" }),
  deleteProjectSource: (c) => c.deleteProjectSource("p1", "a.ts", { operationId: "op1", checkoutTarget: "project" }),
  getProjectSourceIndex: (c) => c.getProjectSourceIndex("p1"),
  searchProjectSource: (c) => c.searchProjectSource("p1", "needle"),
  listProjectSourceSymbols: (c) => c.listProjectSourceSymbols("p1", "a.ts"),
  resolveProjectSourceDefinition: (c) => c.resolveProjectSourceDefinition("p1", empty()),
  browseProjectSource: (c) => c.browseProjectSource("p1"),

  // StorageClient
  getHistoryStorage: (c) => c.getHistoryStorage("p1"),
  updateHistoryStorage: (c) => c.updateHistoryStorage(empty()),
  previewHistoryRetention: (c) => c.previewHistoryRetention(empty()),
  pruneHistory: (c) => c.pruneHistory(empty()),
  createHistoryProtection: (c) => c.createHistoryProtection(empty()),
  deleteHistoryProtection: (c) => c.deleteHistoryProtection("prot1"),
  getLocalData: (c) => c.getLocalData(),
  clearLocalData: (c) => c.clearLocalData(empty()),
  exportBackup: (c) => c.exportBackup(),
  getBackupCapabilities: (c) => c.getBackupCapabilities(),
  restoreBackup: (c) => c.restoreBackup(new Uint8Array([1])),
  restoreRecoverySnapshot: (c) => c.restoreRecoverySnapshot(),
  resetStore: (c) => c.resetStore(),

  // WatchesClient
  getProjectWatchSnapshot: (c) => c.getProjectWatchSnapshot("p1"),
  createStandingWatch: (c) => c.createStandingWatch("p1", empty()),
  getProjectWatch: (c) => c.getProjectWatch("p1", "w1"),
  updateStandingWatch: (c) => c.updateStandingWatch("p1", "w1", empty()),
  deleteStandingWatch: (c) => c.deleteStandingWatch("p1", "w1", 1),
  pauseStandingWatch: (c) => c.pauseStandingWatch("p1", "w1", empty()),
  resumeStandingWatch: (c) => c.resumeStandingWatch("p1", "w1", empty()),
  runStandingWatchNow: (c) => c.runStandingWatchNow("p1", "w1", empty()),
  listWatchRuns: (c) => c.listWatchRuns("p1", "w1"),
  listWatches: (c) => c.listWatches("s1"),
  getWatch: (c) => c.getWatch("s1", "wh1"),
  updateWatchDelivery: (c) => c.updateWatchDelivery("s1", "wh1", empty()),
  cancelWatch: (c) => c.cancelWatch("s1", "wh1"),
  keepWatch: (c) => c.keepWatch("s1", "wh1", empty()),

  // WorkflowsClient
  listWorkflows: (c) => c.listWorkflows({ projectId: "p1" }),
  composeWorkflow: (c) => c.composeWorkflow("s1", "name: demo"),
  listWorkflowTemplates: (c) => c.listWorkflowTemplates(),
  composeWorkflowFromTemplate: (c) => c.composeWorkflowFromTemplate("s1", empty()),
  persistWorkflow: (c) => c.persistWorkflow("s1", "wf1", empty()),
  listSessionWorkflowRuns: (c) => c.listSessionWorkflowRuns("s1"),
  getActiveWorkflowRun: (c) => c.getActiveWorkflowRun("s1"),
  startWorkflowRun: (c) => c.startWorkflowRun("s1", empty()),
  exitWorkflowRun: (c) => c.exitWorkflowRun("run1"),
  getWorkflowRun: (c) => c.getWorkflowRun("run1"),
  getWorkflowRunReport: (c) => c.getWorkflowRunReport("run1"),
  pauseWorkflowRun: (c) => c.pauseWorkflowRun("run1", empty()),
  resumeWorkflowRun: (c) => c.resumeWorkflowRun("run1", empty()),
  cancelWorkflowRun: (c) => c.cancelWorkflowRun("run1", empty()),
  advanceWorkflowRun: (c) => c.advanceWorkflowRun("run1", empty()),
  fireWorkflowTransition: (c) => c.fireWorkflowTransition("run1", "tr1", empty()),
  resolveWorkflowDecision: (c) => c.resolveWorkflowDecision("run1", "phase1", empty()),
  resolveWorkflowFeedback: (c) => c.resolveWorkflowFeedback("run1", "phase1", empty()),
  resolveWorkflowSecret: (c) => c.resolveWorkflowSecret("run1", "phase1", empty()),

  // SourceViewsClient (all 12 methods)
  replaceSourceViewportInterest: (c) => c.replaceSourceViewportInterest("p1", "v1", "int1", empty()),
  releaseSourceViewportInterest: (c) => c.releaseSourceViewportInterest("p1", "v1", "int1"),
  createSourcePresentation: (c) => c.createSourcePresentation("p1", "v1", empty()),
  releaseSourcePresentation: (c) => c.releaseSourcePresentation("p1", "v1", "pres1"),
  createSourceView: (c) => c.createSourceView("p1", empty()),
  getSourceView: (c) => c.getSourceView("p1", "v1"),
  applySourceViewIntent: (c) => c.applySourceViewIntent("p1", "v1", empty()),
  releaseSourceView: (c) => c.releaseSourceView("p1", "v1"),
  getSourceViewRows: (c) => c.getSourceViewRows("p1", "v1", { presentation_id: "pres1" }),
  locateSourceView: (c) => c.locateSourceView("p1", "v1", { presentation_id: "pres1", line: 1, side: "after" }),
  searchSourceView: (c) => c.searchSourceView("p1", "v1", { presentation_id: "pres1", q: "needle" }),
  digestSourceComparisons: (c) => c.digestSourceComparisons("p1", empty()),
};

describe("client-impl observed request contract", () => {
  afterEach(() => {
    vi.unstubAllGlobals();
  });

  it("exercises every LycaonClient method against its declared OpenAPI operation", async () => {
    const recorded: { path: string; method: string }[] = [];
    const fetchMock = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const parsed = new URL(typeof input === "string" ? input : input instanceof URL ? input.toString() : input.url);
      const method = (init?.method ?? (input instanceof Request ? input.method : "GET")).toUpperCase();
      recorded.push({
        path: `${parsed.pathname}${parsed.search}`,
        method,
      });
      return new Response(JSON.stringify({ artifacts: [], workers: [], max_archive_bytes: 1024 }), {
        status: 200,
        headers: { "Content-Type": "application/json" },
      });
    });
    vi.stubGlobal("fetch", fetchMock);

    const client = createLycaonClient({
      baseUrl: "http://127.0.0.1:8787",
      apiToken: "token",
    });

    const invocationNames = Object.keys(clientInvocations).sort();
    const runtimeNames = Object.keys(client).sort();
    expect(invocationNames).toEqual(runtimeNames);

    for (const methodName of invocationNames as ClientMethod[]) {
      recorded.length = 0;
      await clientInvocations[methodName](client);

      const expectedOps: readonly OperationId[] = multiRequestOperations[methodName] ?? [methodName];
      expect(recorded.length, `${methodName} request count`).toBe(expectedOps.length);

      for (let i = 0; i < expectedOps.length; i++) {
        const observed = recorded[i]!;
        const expectedOpId = expectedOps[i]!;
        assertOperationQuery(observed.path, observed.method);
        const matched = assertOperationRequest(observed.path, observed.method);
        expect(matched, `${methodName}[${i}] matched operation`).toBe(API_OPERATIONS[expectedOpId]);
      }
    }
  });

  it("rejects route suffix drift and unsupported methods", () => {
    expect(() =>
      assertOperationRequest("/v1/projects/p1/source/views/v1/apply-typo", "POST"),
    ).toThrow(OperationContractError);
    expect(() =>
      assertOperationQuery("/v1/projects/p1/source/views/v1/apply-typo", "POST"),
    ).toThrow(OperationContractError);
    expect(() =>
      assertOperationRequest("/v1/projects/p1/source/rename", "DELETE"),
    ).toThrow(OperationContractError);
  });

  it("distinguishes a wrong valid endpoint or verb from the method's declared operation", () => {
    const validOtherOperation = assertOperationRequest("/v1/projects/p1/source", "DELETE");
    expect(validOtherOperation).toBe(API_OPERATIONS.deleteProjectSource);
    expect(validOtherOperation).not.toBe(API_OPERATIONS.renameProjectSource);
  });

  it("transmits base_sha256 on deleteProjectSource when a reviewed digest is supplied", async () => {
    const urls: string[] = [];
    vi.stubGlobal(
      "fetch",
      vi.fn(async (input: RequestInfo | URL) => {
        urls.push(typeof input === "string" ? input : input instanceof URL ? input.toString() : input.url);
        return new Response(JSON.stringify({}), {
          status: 200,
          headers: { "Content-Type": "application/json" },
        });
      }),
    );

    const client = createLycaonClient({
      baseUrl: "http://127.0.0.1:8787",
      apiToken: "token",
    });

    await client.deleteProjectSource("p1", "a.ts", {
      checkoutTarget: "project",
      operationId: "op-digest",
      baseSha256: "deadbeef0123456789",
    });
    await client.deleteProjectSource("p1", "b.ts", {
      checkoutTarget: "project",
      operationId: "op-nodigest",
    });

    expect(urls).toHaveLength(2);
    const withDigest = new URL(urls[0]!);
    expect(withDigest.pathname).toBe("/v1/projects/p1/source");
    expect(withDigest.searchParams.get("base_sha256")).toBe("deadbeef0123456789");
    expect(withDigest.searchParams.get("operation_id")).toBe("op-digest");
    assertOperationQuery(withDigest.pathname + withDigest.search, "DELETE");

    const withoutDigest = new URL(urls[1]!);
    expect(withoutDigest.searchParams.has("base_sha256")).toBe(false);
    assertOperationQuery(withoutDigest.pathname + withoutDigest.search, "DELETE");
  });
});
