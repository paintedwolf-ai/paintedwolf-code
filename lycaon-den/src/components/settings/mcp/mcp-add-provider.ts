import { createSignal } from "solid-js";
import type { CreateMcpProviderRequest, McpRecipe } from "../../../api/types.ts";
import { noticeFromInput, type AppNotice } from "../../../notices/notice-model.ts";
import { APP_SCOPE } from "../../../notices/notice-scope.ts";
import { applyCredentialWire } from "../../../settings/mcp/mcp-provider-model.ts";

import { classifyMcpHttpUrl } from "../../../settings/mcp/mcp-http-url.ts";

import { type AddDraft, emptyAddDraft, parseEnvText } from "./mcp-connection-draft.ts";
import type { McpSettingsScope } from "./McpSettingsPanel.tsx";
import { createSettingsWriter } from "../settings-write-error.ts";

type McpAddProviderOptions = Pick<McpSettingsScope, "currentClient" | "projectId" | "projectLocal" | "catchNotice" | "reloadProviders"> & {
  selectProviderId: (id: string) => void;
};

export function createMcpAddProvider({ currentClient, projectId, projectLocal, catchNotice, reloadProviders, selectProviderId }: McpAddProviderOptions) {
  const writer = createSettingsWriter({
    client: currentClient,
    projectId,
    formatError: (err) => catchNotice(err).message,
    showInline: (message, err, phase) =>
      setAddError(
        phase === "write"
          ? catchNotice(err)
          : noticeFromInput({ severity: "error", title: message, message }, APP_SCOPE),
      ),
  });
  const [addOpen, setAddOpen] = createSignal(false);
  const [addStep, setAddStep] = createSignal<"pick" | "custom">("pick");
  const [addCustomClass, setAddCustomClass] = createSignal<"local" | "web">(
    "local",
  );
  const [recipes, setRecipes] = createSignal<McpRecipe[]>([]);
  const [addDraft, setAddDraft] = createSignal<AddDraft>(emptyAddDraft());
  const [addError, setAddError] = createSignal<AppNotice | undefined>();
  const [addBusy, setAddBusy] = createSignal(false);
  const addReady = () => {
    const d = addDraft();
    if (!d.id.trim()) return false;
    if (d.transport === "stdio") return Boolean(d.command.trim());
    const loopbackOnly =
      projectLocal() || addCustomClass() === "local";
    const classified = classifyMcpHttpUrl(d.url, loopbackOnly);
    if (!classified.ok) return false;
    if (addCustomClass() === "web" && classified.kind === "loopback") {
      return false;
    }
    return true;
  };

  const openAdd = () => {
    setAddDraft(emptyAddDraft());
    setAddError(undefined);
    setAddStep("pick");
    setAddCustomClass("local");
    setAddOpen(true);
    void (async () => {
      try {
        const catalog = await currentClient().listMcpRecipes(projectId());
        setRecipes(catalog.recipes ?? []);
      } catch (err) {
        setAddError(catchNotice(err));
        setRecipes([]);
      }
    })();
  };

  const closeAdd = () => {
    if (addBusy()) return;
    setAddOpen(false);
    setAddStep("pick");
    setAddCustomClass("local");
  };

  const saveAdd = async () => {
    const d = addDraft();
    const id = d.id.trim();
    const body: CreateMcpProviderRequest = {
      source: "custom",
      id,
      enabled: false,
    };
    if (d.transport === "stdio") {
      body.command = d.command.trim();
      if (d.args.length) body.args = [...d.args];
      const env = parseEnvText(d.envText);
      if (env) body.env = env;
    } else {
      const loopbackOnly =
        projectLocal() || addCustomClass() === "local";
      const classified = classifyMcpHttpUrl(d.url, loopbackOnly);
      if (!classified.ok) {
        return;
      }
      if (addCustomClass() === "web" && classified.kind === "loopback") {
        return;
      }
      body.url = classified.url;
      if (addCustomClass() !== "local" && d.token.trim()) {
        body.token = d.token.trim();
        applyCredentialWire(body, d.credentialWire, d.credentialHeader, {
          omitDefault: true,
        });
      }
    }
    setAddBusy(true);
    setAddError(undefined);
    await writer.run({
      setting: "MCP provider",
      write: ({ client: startClient, projectId: startProjectId }) =>
        startClient.createMcpProvider(
          body,
          typeof startProjectId === "string" ? startProjectId : undefined,
        ),
      onSuccess: () => {
        selectProviderId(id);
      },
      reload: async () => {
        await reloadProviders();
        setAddOpen(false);
        setAddStep("pick");
      },
      onFinally: () => {
        if (writer.isMounted()) setAddBusy(false);
      },
    });
  };

  const addRecipe = async (recipe: McpRecipe) => {
    if (recipe.added) {
      setAddOpen(false);
      selectProviderId(recipe.id);
      return;
    }
    setAddBusy(true);
    setAddError(undefined);
    await writer.run({
      setting: `MCP recipe (${recipe.id})`,
      write: ({ client: startClient, projectId: startProjectId }) =>
        startClient.createMcpProvider(
          { source: "recipe", recipe_id: recipe.id },
          typeof startProjectId === "string" ? startProjectId : undefined,
        ),
      onSuccess: (created) => {
        selectProviderId(created.id);
      },
      reload: async () => {
        await reloadProviders();
        setAddOpen(false);
        setAddStep("pick");
      },
      onFinally: () => {
        if (writer.isMounted()) setAddBusy(false);
      },
    });
  };

  return { addOpen, addStep, setAddStep, addCustomClass, setAddCustomClass, recipes, addDraft, setAddDraft, addError, setAddError, addBusy, addReady, openAdd, closeAdd, saveAdd, addRecipe };
}
