"use client";

/**
 * MailContactsPanel
 *
 * Surfaces Agent Mail server health/projects and cross-agent contact handshakes:
 *   - GET  /api/v1/mail/health & GET /api/v1/mail/projects (on-demand)
 *   - GET  /api/v1/mail/contacts?agent_name=... (on-demand)
 *   - PUT  /api/v1/mail/contacts/policy (open | auto | contacts_only | block_all)
 *   - POST /api/v1/mail/contacts/request (cross-agent / cross-project handshake)
 *   - POST /api/v1/mail/contacts/respond (accept or reject contact request)
 */

import { useState, type FormEvent } from "react";
import { useMutation, useQuery } from "@tanstack/react-query";
import {
  apiFetch,
  formatApiErrorMessage,
  type ApiEnvelope,
} from "@/lib/api/client";

export interface MailContactEntry {
  to?: string;
  to_agent?: string;
  agent_name?: string;
  from?: string;
  from_agent?: string;
  status?: string;
  reason?: string;
  approved?: boolean;
  expires_ts?: string;
}

interface MailContactsListResponse extends ApiEnvelope {
  contacts: MailContactEntry[];
  count: number;
}

interface MailHealthResponse extends ApiEnvelope {
  available?: boolean;
  healthy?: boolean;
  status?: string;
  server_url?: string;
  error?: string;
}

interface MailProjectRecord {
  id?: number;
  slug?: string;
  human_key?: string;
}

interface MailProjectsResponse extends ApiEnvelope {
  projects?: MailProjectRecord[];
  count?: number;
}

interface ContactPolicyUpdateResponse extends ApiEnvelope {
  agent_name: string;
  policy: string;
}

interface ContactRequestResponse extends ApiEnvelope {
  from_agent: string;
  to_agent: string;
  status: string;
}

interface ContactRespondResponse extends ApiEnvelope {
  to_agent: string;
  from_agent: string;
  accepted: boolean;
  status?: string;
}

export function MailContactsPanel({
  selectedAgentName,
}: {
  selectedAgentName: string;
}) {
  const [contactsRequested, setContactsRequested] = useState(false);
  const [healthRequested, setHealthRequested] = useState(false);

  // Contact Policy state
  const [policyValue, setPolicyValue] = useState<
    "open" | "auto" | "contacts_only" | "block_all"
  >("auto");
  const [policyConfirmation, setPolicyConfirmation] = useState<string | null>(
    null
  );
  const [policyError, setPolicyError] = useState<string | null>(null);

  // Request Contact state
  const [targetAgent, setTargetAgent] = useState("");
  const [targetProject, setTargetProject] = useState("");
  const [requestReason, setRequestReason] = useState("");
  const [requestStatusMsg, setRequestStatusMsg] = useState<string | null>(null);
  const [requestError, setRequestError] = useState<string | null>(null);

  // Respond Contact state
  const [requesterAgent, setRequesterAgent] = useState("");
  const [respondStatusMsg, setRespondStatusMsg] = useState<string | null>(null);
  const [respondError, setRespondError] = useState<string | null>(null);

  // Agent Identity Detail & Thread Summary state
  const [agentDetailRequested, setAgentDetailRequested] = useState(false);
  const [threadIdInput, setThreadIdInput] = useState("");
  const [threadSummaryResult, setThreadSummaryResult] = useState<
    (ApiEnvelope & Record<string, unknown>) | null
  >(null);
  const [threadSummaryError, setThreadSummaryError] = useState<string | null>(
    null
  );

  const agentDetailQuery = useQuery({
    queryKey: ["mail", "agent-detail", selectedAgentName],
    queryFn: () =>
      apiFetch<
        ApiEnvelope & {
          agent?: {
            name?: string;
            program?: string;
            model?: string;
            task_description?: string;
          };
          name?: string;
          program?: string;
          model?: string;
        }
      >(`/api/v1/mail/agents/${encodeURIComponent(selectedAgentName)}`),
    enabled: agentDetailRequested && Boolean(selectedAgentName),
    retry: false,
  });

  const threadSummaryMutation = useMutation({
    mutationFn: (threadId: string) =>
      apiFetch<ApiEnvelope & Record<string, unknown>>(
        `/api/v1/mail/threads/${encodeURIComponent(threadId)}/summary?include_examples=true`,
        { timeoutMs: 45_000 }
      ),
    onSuccess: (res) => {
      setThreadSummaryResult(res);
      setThreadSummaryError(null);
    },
    onError: (err) => {
      setThreadSummaryResult(null);
      setThreadSummaryError(formatApiErrorMessage(err));
    },
  });

  const contactsQuery = useQuery({
    queryKey: ["mail", "contacts", selectedAgentName],
    queryFn: () =>
      apiFetch<MailContactsListResponse>(
        `/api/v1/mail/contacts?agent_name=${encodeURIComponent(selectedAgentName)}`
      ),
    enabled: contactsRequested && Boolean(selectedAgentName),
    retry: false,
  });

  const healthQuery = useQuery({
    queryKey: ["mail", "health"],
    queryFn: () => apiFetch<MailHealthResponse>("/api/v1/mail/health"),
    enabled: healthRequested,
    retry: false,
  });

  const projectsQuery = useQuery({
    queryKey: ["mail", "projects"],
    queryFn: () => apiFetch<MailProjectsResponse>("/api/v1/mail/projects"),
    enabled: healthRequested,
    retry: false,
  });

  const setPolicyMutation = useMutation({
    mutationFn: () =>
      apiFetch<ContactPolicyUpdateResponse>("/api/v1/mail/contacts/policy", {
        method: "PUT",
        body: JSON.stringify({
          agent_name: selectedAgentName,
          policy: policyValue,
        }),
      }),
    onSuccess: (res) => {
      setPolicyConfirmation(
        `Updated contact policy for ${res.agent_name} to "${res.policy}".`
      );
      setPolicyError(null);
    },
    onError: (err) => {
      setPolicyError(formatApiErrorMessage(err));
    },
  });

  const requestContactMutation = useMutation({
    mutationFn: () =>
      apiFetch<ContactRequestResponse>("/api/v1/mail/contacts/request", {
        method: "POST",
        body: JSON.stringify({
          from_agent: selectedAgentName,
          to_agent: targetAgent.trim(),
          ...(targetProject.trim() ? { to_project: targetProject.trim() } : {}),
          ...(requestReason.trim() ? { reason: requestReason.trim() } : {}),
        }),
      }),
    onSuccess: (res) => {
      setRequestStatusMsg(
        `Contact handshake ${res.from_agent} → ${res.to_agent}: ${res.status || "requested"}.`
      );
      setRequestError(null);
      setTargetAgent("");
      setRequestReason("");
      if (contactsRequested) {
        void contactsQuery.refetch();
      }
    },
    onError: (err) => {
      setRequestError(formatApiErrorMessage(err));
    },
  });

  const respondContactMutation = useMutation({
    mutationFn: (accept: boolean) =>
      apiFetch<ContactRespondResponse>("/api/v1/mail/contacts/respond", {
        method: "POST",
        body: JSON.stringify({
          to_agent: selectedAgentName,
          from_agent: requesterAgent.trim(),
          accept,
        }),
      }),
    onSuccess: (res) => {
      setRespondStatusMsg(
        `${res.accepted ? "Accepted" : "Rejected"} contact request from ${res.from_agent}.`
      );
      setRespondError(null);
      setRequesterAgent("");
      if (contactsRequested) {
        void contactsQuery.refetch();
      }
    },
    onError: (err) => {
      setRespondError(formatApiErrorMessage(err));
    },
  });

  const handlePolicySubmit = (e: FormEvent) => {
    e.preventDefault();
    if (!selectedAgentName) {
      setPolicyError("Select an active agent first.");
      return;
    }
    setPolicyMutation.mutate();
  };

  const handleRequestSubmit = (e: FormEvent) => {
    e.preventDefault();
    if (!selectedAgentName) {
      setRequestError("Select an active agent first.");
      return;
    }
    if (!targetAgent.trim()) {
      setRequestError("Target agent name is required.");
      return;
    }
    requestContactMutation.mutate();
  };

  const contacts = contactsQuery.data?.contacts ?? [];
  const projects = projectsQuery.data?.projects ?? [];

  return (
    <section
      aria-label="Agent Contacts & Handshake Policy"
      className="rounded-lg border border-gray-200 dark:border-gray-700 bg-white dark:bg-gray-800 p-5 space-y-5"
    >
      <div className="flex flex-col sm:flex-row sm:items-center sm:justify-between gap-3">
        <div>
          <h2 className="text-lg font-semibold text-gray-900 dark:text-white">
            Agent Contacts & Handshake Policy
          </h2>
          <p className="text-xs text-gray-500 dark:text-gray-400">
            Manage cross-agent contact links, contact policy (<code className="font-mono">/api/v1/mail/contacts/*</code>), and Agent Mail server projects.
          </p>
        </div>

        <div className="flex flex-wrap gap-2">
          <button
            type="button"
            disabled={!selectedAgentName || contactsQuery.isFetching}
            onClick={() => {
              if (contactsRequested) {
                void contactsQuery.refetch();
              } else {
                setContactsRequested(true);
              }
            }}
            className="rounded-md border border-gray-300 dark:border-gray-600 bg-white dark:bg-gray-900 px-3 py-1.5 text-xs font-medium text-gray-700 dark:text-gray-200 hover:bg-gray-50 dark:hover:bg-gray-700 disabled:opacity-50"
          >
            {contactsQuery.isFetching
              ? "Loading Contacts…"
              : contactsRequested
                ? "Refresh Contacts"
                : "Load Contacts"}
          </button>

          <button
            type="button"
            disabled={healthQuery.isFetching || projectsQuery.isFetching}
            onClick={() => {
              if (healthRequested) {
                void healthQuery.refetch();
                void projectsQuery.refetch();
              } else {
                setHealthRequested(true);
              }
            }}
            className="rounded-md border border-blue-300 dark:border-blue-700 bg-blue-50 dark:bg-blue-900/20 px-3 py-1.5 text-xs font-medium text-blue-800 dark:text-blue-200 hover:bg-blue-100 dark:hover:bg-blue-900/40 disabled:opacity-50"
          >
            {healthQuery.isFetching
              ? "Checking…"
              : "Check Mail Health & Projects"}
          </button>
        </div>
      </div>

      {healthRequested && (healthQuery.data || projectsQuery.data) && (
        <div
          data-testid="mail-health-projects-banner"
          className="rounded-md border border-blue-200 dark:border-blue-800 bg-blue-50/70 dark:bg-blue-900/20 p-3 text-xs text-blue-900 dark:text-blue-200 flex flex-wrap items-center justify-between gap-2"
        >
          <span>
            Mail Server:{" "}
            <strong>
              {healthQuery.data?.status ||
                (healthQuery.data?.available === false ||
                healthQuery.data?.healthy === false
                  ? "unavailable"
                  : "healthy")}
            </strong>
            {healthQuery.data?.server_url
              ? ` (${healthQuery.data.server_url})`
              : ""}
            {healthQuery.data?.error ? ` — ${healthQuery.data.error}` : ""}
          </span>
          <span>
            Registered Projects:{" "}
            <strong>{projectsQuery.data?.count ?? projects.length}</strong>
            {projects.length > 0
              ? ` (${projects
                  .slice(0, 4)
                  .map((p) => p.slug || p.human_key || String(p.id ?? ""))
                  .filter(Boolean)
                  .join(", ")})`
              : ""}
          </span>
        </div>
      )}

      {contactsRequested && (
        <div
          data-testid="mail-contacts-list"
          className="rounded-md border border-gray-200 dark:border-gray-700 bg-gray-50/60 dark:bg-gray-900/30 p-3 text-xs space-y-2"
        >
          <div className="font-semibold text-gray-800 dark:text-gray-200">
            Contacts for <span className="font-mono">{selectedAgentName}</span> (
            {contacts.length})
          </div>
          {contactsQuery.isFetching && !contactsQuery.data ? (
            <div className="text-gray-500 dark:text-gray-400">
              Loading contacts…
            </div>
          ) : contactsQuery.error ? (
            <div className="text-red-600 dark:text-red-400">
              {formatApiErrorMessage(contactsQuery.error)}
            </div>
          ) : contacts.length === 0 ? (
            <div className="text-gray-500 dark:text-gray-400">
              No active contact links recorded for this agent.
            </div>
          ) : (
            <ul className="divide-y divide-gray-200 dark:divide-gray-700">
              {contacts.map((c, idx) => {
                const peer =
                  c.to_agent ||
                  c.to ||
                  c.agent_name ||
                  c.from_agent ||
                  c.from ||
                  `contact-${idx}`;
                return (
                  <li
                    key={`${idx}-${peer}`}
                    className="py-1.5 flex items-center justify-between gap-2"
                  >
                    <span className="font-mono font-medium text-gray-900 dark:text-white">
                      {peer}
                    </span>
                    <span className="text-gray-500 dark:text-gray-400">
                      {c.status || "linked"}
                      {c.reason ? ` · ${c.reason}` : ""}
                    </span>
                  </li>
                );
              })}
            </ul>
          )}
        </div>
      )}

      <div className="grid gap-4 lg:grid-cols-3">
        {/* 1. Contact Policy */}
        <form
          onSubmit={handlePolicySubmit}
          aria-label="Contact Policy Form"
          className="rounded-md border border-gray-200 dark:border-gray-700 bg-gray-50/50 dark:bg-gray-900/30 p-4 space-y-3"
        >
          <div className="text-sm font-semibold text-gray-900 dark:text-white">
            Contact Policy
          </div>
          <div>
            <label
              htmlFor="mail-contact-policy"
              className="block text-xs font-medium text-gray-700 dark:text-gray-300 mb-1"
            >
              Inbound Policy ({selectedAgentName || "no agent selected"})
            </label>
            <select
              id="mail-contact-policy"
              value={policyValue}
              onChange={(e) =>
                setPolicyValue(
                  e.target.value as
                    | "open"
                    | "auto"
                    | "contacts_only"
                    | "block_all"
                )
              }
              className="w-full rounded-md border border-gray-300 dark:border-gray-600 bg-white dark:bg-gray-900 px-2.5 py-1.5 text-xs text-gray-900 dark:text-white"
            >
              <option value="open">open (accept all)</option>
              <option value="auto">auto (approve project peers)</option>
              <option value="contacts_only">contacts_only (strict)</option>
              <option value="block_all">block_all</option>
            </select>
          </div>
          <button
            type="submit"
            disabled={!selectedAgentName || setPolicyMutation.isPending}
            className="rounded-md bg-blue-600 px-3 py-1.5 text-xs font-medium text-white hover:bg-blue-700 disabled:opacity-50"
          >
            {setPolicyMutation.isPending
              ? "Saving…"
              : "Save Contact Policy"}
          </button>
          {policyError && (
            <div className="text-xs text-red-600 dark:text-red-400">
              {policyError}
            </div>
          )}
          {policyConfirmation && (
            <div
              data-testid="mail-contact-policy-confirmation"
              className="text-xs text-emerald-700 dark:text-emerald-300"
            >
              {policyConfirmation}
            </div>
          )}
        </form>

        {/* 2. Request Contact Handshake */}
        <form
          onSubmit={handleRequestSubmit}
          aria-label="Request Contact Form"
          className="rounded-md border border-gray-200 dark:border-gray-700 bg-gray-50/50 dark:bg-gray-900/30 p-4 space-y-2.5"
        >
          <div className="text-sm font-semibold text-gray-900 dark:text-white">
            Request Contact Handshake
          </div>
          <div>
            <label
              htmlFor="mail-contact-to-agent"
              className="block text-xs font-medium text-gray-700 dark:text-gray-300 mb-1"
            >
              Target Agent
            </label>
            <input
              id="mail-contact-to-agent"
              value={targetAgent}
              onChange={(e) => setTargetAgent(e.target.value)}
              placeholder="GreenCastle"
              className="w-full rounded-md border border-gray-300 dark:border-gray-600 bg-white dark:bg-gray-900 px-2.5 py-1.5 text-xs text-gray-900 dark:text-white"
            />
          </div>
          <div>
            <label
              htmlFor="mail-contact-to-project"
              className="block text-xs font-medium text-gray-700 dark:text-gray-300 mb-1"
            >
              Target Project (optional)
            </label>
            <input
              id="mail-contact-to-project"
              value={targetProject}
              onChange={(e) => setTargetProject(e.target.value)}
              placeholder="/data/projects/other"
              className="w-full rounded-md border border-gray-300 dark:border-gray-600 bg-white dark:bg-gray-900 px-2.5 py-1.5 text-xs font-mono text-gray-900 dark:text-white"
            />
          </div>
          <div>
            <label
              htmlFor="mail-contact-reason"
              className="block text-xs font-medium text-gray-700 dark:text-gray-300 mb-1"
            >
              Reason (optional)
            </label>
            <input
              id="mail-contact-reason"
              value={requestReason}
              onChange={(e) => setRequestReason(e.target.value)}
              placeholder="Coordinate API schema sync"
              className="w-full rounded-md border border-gray-300 dark:border-gray-600 bg-white dark:bg-gray-900 px-2.5 py-1.5 text-xs text-gray-900 dark:text-white"
            />
          </div>
          <button
            type="submit"
            disabled={!selectedAgentName || requestContactMutation.isPending}
            className="rounded-md bg-indigo-600 px-3 py-1.5 text-xs font-medium text-white hover:bg-indigo-700 disabled:opacity-50"
          >
            {requestContactMutation.isPending
              ? "Requesting…"
              : "Send Contact Request"}
          </button>
          {requestError && (
            <div className="text-xs text-red-600 dark:text-red-400">
              {requestError}
            </div>
          )}
          {requestStatusMsg && (
            <div
              data-testid="mail-contact-request-confirmation"
              className="text-xs text-emerald-700 dark:text-emerald-300"
            >
              {requestStatusMsg}
            </div>
          )}
        </form>

        {/* 3. Respond to Contact Request */}
        <div
          role="region"
          aria-label="Respond to Contact Request"
          className="rounded-md border border-gray-200 dark:border-gray-700 bg-gray-50/50 dark:bg-gray-900/30 p-4 space-y-2.5"
        >
          <div className="text-sm font-semibold text-gray-900 dark:text-white">
            Respond to Contact Request
          </div>
          <div>
            <label
              htmlFor="mail-contact-from-agent"
              className="block text-xs font-medium text-gray-700 dark:text-gray-300 mb-1"
            >
              Requester Agent
            </label>
            <input
              id="mail-contact-from-agent"
              value={requesterAgent}
              onChange={(e) => setRequesterAgent(e.target.value)}
              placeholder="RedStone"
              className="w-full rounded-md border border-gray-300 dark:border-gray-600 bg-white dark:bg-gray-900 px-2.5 py-1.5 text-xs text-gray-900 dark:text-white"
            />
          </div>
          <div className="flex flex-wrap gap-2">
            <button
              type="button"
              disabled={
                !selectedAgentName ||
                !requesterAgent.trim() ||
                respondContactMutation.isPending
              }
              onClick={() => respondContactMutation.mutate(true)}
              className="rounded-md bg-emerald-600 px-3 py-1.5 text-xs font-medium text-white hover:bg-emerald-700 disabled:opacity-50"
            >
              Accept Contact
            </button>
            <button
              type="button"
              disabled={
                !selectedAgentName ||
                !requesterAgent.trim() ||
                respondContactMutation.isPending
              }
              onClick={() => respondContactMutation.mutate(false)}
              className="rounded-md border border-red-300 dark:border-red-700 px-3 py-1.5 text-xs font-medium text-red-700 dark:text-red-300 hover:bg-red-50 dark:hover:bg-red-900/20 disabled:opacity-50"
            >
              Reject Contact
            </button>
          </div>
          {respondError && (
            <div className="text-xs text-red-600 dark:text-red-400">
              {respondError}
            </div>
          )}
          {respondStatusMsg && (
            <div
              data-testid="mail-contact-respond-confirmation"
              className="text-xs text-emerald-700 dark:text-emerald-300"
            >
              {respondStatusMsg}
            </div>
          )}
        </div>
      </div>

      {/* Agent Identity Detail & Thread Summary */}
      <div className="grid gap-4 lg:grid-cols-2 pt-2 border-t border-gray-200 dark:border-gray-700">
        <div className="rounded-md border border-gray-200 dark:border-gray-700 bg-gray-50/50 dark:bg-gray-900/30 p-4 space-y-2.5">
          <div className="flex items-center justify-between gap-2">
            <div className="text-sm font-semibold text-gray-900 dark:text-white">
              Agent Identity Profile
            </div>
            <button
              type="button"
              disabled={!selectedAgentName || agentDetailQuery.isFetching}
              onClick={() =>
                agentDetailRequested
                  ? void agentDetailQuery.refetch()
                  : setAgentDetailRequested(true)
              }
              className="rounded border border-gray-300 dark:border-gray-600 bg-white dark:bg-gray-800 px-2.5 py-1 text-xs font-medium text-gray-700 dark:text-gray-200 hover:bg-gray-50 dark:hover:bg-gray-700 disabled:opacity-50"
            >
              Inspect Selected Agent
            </button>
          </div>
          {agentDetailRequested && agentDetailQuery.error && (
            <div
              role="alert"
              className="rounded border border-red-200 bg-red-50 px-2.5 py-1.5 text-xs text-red-700 dark:border-red-800 dark:bg-red-900/20 dark:text-red-300"
            >
              {formatApiErrorMessage(agentDetailQuery.error)}
            </div>
          )}
          {agentDetailRequested && agentDetailQuery.data && (
            <div
              data-testid="mail-agent-identity-detail"
              className="text-xs font-mono text-gray-800 dark:text-gray-200"
            >
              {agentDetailQuery.data.agent?.name ||
                agentDetailQuery.data.name ||
                selectedAgentName}{" "}
              ·{" "}
              {agentDetailQuery.data.agent?.program ||
                agentDetailQuery.data.program ||
                "agent"}{" "}
              (
              {agentDetailQuery.data.agent?.model ||
                agentDetailQuery.data.model ||
                "default"}
              )
            </div>
          )}
        </div>

        <div className="rounded-md border border-gray-200 dark:border-gray-700 bg-gray-50/50 dark:bg-gray-900/30 p-4 space-y-2.5">
          <div className="text-sm font-semibold text-gray-900 dark:text-white">
            Thread Summary
          </div>
          <div className="flex flex-wrap items-center gap-2">
            <input
              aria-label="Mail thread ID to summarize"
              value={threadIdInput}
              onChange={(e) => setThreadIdInput(e.target.value)}
              placeholder="Thread ID (e.g. bd-y5y8h)..."
              className="flex-1 min-w-[160px] rounded border border-gray-300 dark:border-gray-600 bg-white dark:bg-gray-900 px-2.5 py-1 text-xs font-mono text-gray-900 dark:text-white"
            />
            <button
              type="button"
              disabled={threadSummaryMutation.isPending}
              onClick={() => {
                if (!threadIdInput.trim()) {
                  setThreadSummaryError("Enter a thread ID to summarize.");
                  return;
                }
                threadSummaryMutation.mutate(threadIdInput.trim());
              }}
              className="rounded bg-blue-600 px-3 py-1 text-xs font-medium text-white hover:bg-blue-700 disabled:opacity-50"
            >
              Summarize Thread
            </button>
          </div>
          {threadSummaryError && (
            <div className="text-xs text-red-600 dark:text-red-400">
              {threadSummaryError}
            </div>
          )}
          {threadSummaryResult && (
            <div
              data-testid="mail-thread-summary-result"
              className="rounded border border-gray-200 dark:border-gray-700 bg-white dark:bg-gray-800 p-2.5 text-xs text-gray-800 dark:text-gray-200 space-y-2"
            >
              {(() => {
                const rawSummary = threadSummaryResult.summary;
                if (typeof rawSummary === "string") {
                  return <div className="whitespace-pre-wrap">{rawSummary}</div>;
                }
                if (rawSummary && typeof rawSummary === "object") {
                  const s = rawSummary as {
                    thread_id?: string;
                    participants?: string[];
                    key_points?: string[];
                    action_items?: string[];
                  };
                  const participants = Array.isArray(s.participants) ? s.participants : [];
                  const keyPoints = Array.isArray(s.key_points) ? s.key_points : [];
                  const actionItems = Array.isArray(s.action_items) ? s.action_items : [];
                  if (participants.length > 0 || keyPoints.length > 0 || actionItems.length > 0) {
                    return (
                      <>
                        {participants.length > 0 && (
                          <div>
                            <div className="font-semibold text-gray-600 dark:text-gray-400">
                              Participants
                            </div>
                            <div className="font-mono">{participants.join(", ")}</div>
                          </div>
                        )}
                        {keyPoints.length > 0 && (
                          <div>
                            <div className="font-semibold text-gray-600 dark:text-gray-400">
                              Key Points
                            </div>
                            <ul className="list-disc pl-4 space-y-0.5">
                              {keyPoints.map((pt, idx) => (
                                <li key={idx}>{pt}</li>
                              ))}
                            </ul>
                          </div>
                        )}
                        {actionItems.length > 0 && (
                          <div>
                            <div className="font-semibold text-gray-600 dark:text-gray-400">
                              Action Items
                            </div>
                            <ul className="list-disc pl-4 space-y-0.5">
                              {actionItems.map((item, idx) => (
                                <li key={idx}>{item}</li>
                              ))}
                            </ul>
                          </div>
                        )}
                      </>
                    );
                  }
                }
                return <div className="font-mono">{JSON.stringify(threadSummaryResult)}</div>;
              })()}
            </div>
          )}
        </div>
      </div>
    </section>
  );
}
