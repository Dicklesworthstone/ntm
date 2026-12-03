"use client";

/**
 * Mail Page
 *
 * Agent mail coordination.
 */

import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { apiFetch, type ApiEnvelope } from "@/lib/api/client";
import { MailContactsPanel } from "@/components/mail/MailContactsPanel";

interface Agent {
  id?: number;
  name: string;
  program?: string;
  model?: string;
  task_description?: string;
  last_active_ts?: string;
}

interface MailAgentsResponse extends ApiEnvelope {
  agents: Agent[];
  count: number;
}

interface InboxMessage {
  id: number;
  subject: string;
  from: string;
  created_ts: string;
  thread_id?: string | null;
  importance: string;
  ack_required: boolean;
  kind?: string;
  body_md?: string;
  read_at?: string | null;
  acknowledged_at?: string | null;
}

function isPendingAck(message: InboxMessage): boolean {
  return Boolean(message.ack_required && !message.acknowledged_at);
}

interface MailInboxResponse extends ApiEnvelope {
  messages: InboxMessage[];
  count: number;
}

interface ThreadSummary {
  thread_id: string;
  participants: string[];
  key_points: string[];
  action_items: string[];
}

interface ThreadSummaryResponse extends ApiEnvelope {
  summary: ThreadSummary;
}

interface Reservation {
  id: number;
  path_pattern: string;
  agent_name: string;
  exclusive: boolean;
  reason?: string;
  created_ts?: string;
  expires_ts?: string;
  released_ts?: string | null;
}

interface ReservationConflict {
  path: string;
  holders: string[];
}

interface ReservationsResponse extends ApiEnvelope {
  reservations: Reservation[];
  count: number;
}

interface ReservationConflictsResponse extends ApiEnvelope {
  conflicts: ReservationConflict[];
  has_conflicts: boolean;
}

interface MailSearchResultItem {
  id: number;
  subject: string;
  from: string;
  created_ts: string;
  thread_id?: string | null;
  importance: string;
  ack_required: boolean;
}

interface MailSearchResponse extends ApiEnvelope {
  results: MailSearchResultItem[];
  count: number;
  query: string;
}

type Notice = { type: "success" | "error"; message: string };

type ImportanceFilter = "all" | "normal" | "high" | "urgent";

const AGENT_STORAGE_KEY = "ntm-mail-agent";

function getErrorMessage(error: unknown): string {
  if (error instanceof Error) return error.message;
  return "Unexpected error";
}

function formatTimestamp(value?: string | null): string {
  if (!value) return "—";
  const date = new Date(value);
  if (Number.isNaN(date.getTime())) return value;
  return date.toLocaleString();
}

function formatShortDate(value?: string | null): string {
  if (!value) return "—";
  const date = new Date(value);
  if (Number.isNaN(date.getTime())) return value;
  return date.toLocaleDateString();
}

function importanceBadge(importance: string): string {
  switch (importance) {
    case "urgent":
      return "bg-red-100 text-red-700 dark:bg-red-900/30 dark:text-red-300";
    case "high":
      return "bg-orange-100 text-orange-700 dark:bg-orange-900/30 dark:text-orange-300";
    default:
      return "bg-gray-100 text-gray-600 dark:bg-gray-800 dark:text-gray-300";
  }
}

export default function MailPage() {
  const queryClient = useQueryClient();
  const [agentName, setAgentName] = useState("");
  const [importanceFilter, setImportanceFilter] =
    useState<ImportanceFilter>("all");
  const [ackOnly, setAckOnly] = useState(false);
  const [selectedMessageId, setSelectedMessageId] = useState<number | null>(null);
  const [selectedSearchHit, setSelectedSearchHit] =
    useState<MailSearchResultItem | null>(null);
  const [replyBody, setReplyBody] = useState("");
  const [searchInput, setSearchInput] = useState("");
  const [submittedSearch, setSubmittedSearch] = useState("");
  const [reservationBusyId, setReservationBusyId] = useState<number | null>(null);
  const [confirmForceReleaseId, setConfirmForceReleaseId] = useState<number | null>(null);
  const [notice, setNotice] = useState<Notice | null>(null);
  const noticeTimeoutRef = useRef<ReturnType<typeof setTimeout> | null>(null);
  const [actionBusy, setActionBusy] = useState({
    ack: false,
    read: false,
    reply: false,
    compose: false,
    reserve: false,
  });
  const [composeOpen, setComposeOpen] = useState(false);
  const [composeTo, setComposeTo] = useState("");
  const [composeSubject, setComposeSubject] = useState("");
  const [composeBody, setComposeBody] = useState("");
  const [composeImportance, setComposeImportance] = useState<"normal" | "high" | "urgent">("normal");
  const [composeAckRequired, setComposeAckRequired] = useState(false);
  const [composeThreadId, setComposeThreadId] = useState("");

  const [reserveOpen, setReserveOpen] = useState(false);
  const [reservePaths, setReservePaths] = useState("");
  const [reserveTTL, setReserveTTL] = useState("3600");
  const [reserveExclusive, setReserveExclusive] = useState(true);
  const [reserveReason, setReserveReason] = useState("");

  useEffect(() => {
    return () => {
      if (noticeTimeoutRef.current !== null) {
        clearTimeout(noticeTimeoutRef.current);
      }
    };
  }, []);

  const setStatusNotice = useCallback((next: Notice) => {
    if (noticeTimeoutRef.current !== null) {
      clearTimeout(noticeTimeoutRef.current);
    }
    setNotice(next);
    noticeTimeoutRef.current = setTimeout(() => {
      setNotice(null);
      noticeTimeoutRef.current = null;
    }, 5000);
  }, []);

  useEffect(() => {
    if (typeof window === "undefined") return;
    const stored = localStorage.getItem(AGENT_STORAGE_KEY);
    if (stored) setAgentName(stored);
  }, []);

  useEffect(() => {
    if (typeof window === "undefined") return;
    if (!agentName) {
      localStorage.removeItem(AGENT_STORAGE_KEY);
      return;
    }
    localStorage.setItem(AGENT_STORAGE_KEY, agentName);
  }, [agentName]);

  const agentsQuery = useQuery({
    queryKey: ["mail", "agents"],
    queryFn: () => apiFetch<MailAgentsResponse>("/api/v1/mail/agents"),
    refetchInterval: 60000,
  });

  useEffect(() => {
    if (agentName) return;
    const firstAgent = agentsQuery.data?.agents?.[0]?.name;
    if (firstAgent) {
      setAgentName(firstAgent);
    }
  }, [agentName, agentsQuery.data]);

  const inboxQuery = useQuery({
    queryKey: ["mail", "inbox", agentName],
    queryFn: () =>
      apiFetch<MailInboxResponse>(
        `/api/v1/mail/inbox?agent_name=${encodeURIComponent(
          agentName
        )}&limit=200&include_bodies=true`
      ),
    enabled: agentName.length > 0,
    refetchInterval: 10000,
  });

  const reservationsQuery = useQuery({
    queryKey: ["reservations"],
    queryFn: () => apiFetch<ReservationsResponse>("/api/v1/reservations"),
    refetchInterval: 15000,
  });

  const searchQuery = useQuery({
    queryKey: ["mail", "search", submittedSearch],
    queryFn: () =>
      apiFetch<MailSearchResponse>(
        `/api/v1/mail/search?q=${encodeURIComponent(submittedSearch)}&limit=25`
      ),
    enabled: submittedSearch.length > 0,
  });

  const reservationPaths = useMemo(() => {
    const reservations = reservationsQuery.data?.reservations ?? [];
    const paths = new Set<string>();
    reservations.forEach((reservation) => {
      if (reservation.path_pattern) {
        paths.add(reservation.path_pattern);
      }
    });
    return Array.from(paths);
  }, [reservationsQuery.data]);

  const conflictsQuery = useQuery({
    queryKey: ["reservations", "conflicts", reservationPaths],
    queryFn: () => {
      const query = reservationPaths
        .slice(0, 200)
        .map((path) => `paths=${encodeURIComponent(path)}`)
        .join("&");
      return apiFetch<ReservationConflictsResponse>(
        `/api/v1/reservations/conflicts?${query}`
      );
    },
    enabled: reservationPaths.length > 0,
    refetchInterval: 20000,
  });

  const messageList = useMemo(() => inboxQuery.data?.messages ?? [], [inboxQuery.data?.messages]);

  const filteredMessages = useMemo(() => {
    const sorted = [...messageList].sort((a, b) => {
      const aTime = new Date(a.created_ts).getTime();
      const bTime = new Date(b.created_ts).getTime();
      return bTime - aTime;
    });

    return sorted.filter((message) => {
      if (importanceFilter !== "all" && message.importance !== importanceFilter) {
        return false;
      }
      if (ackOnly && !isPendingAck(message)) {
        return false;
      }
      return true;
    });
  }, [messageList, importanceFilter, ackOnly]);

  useEffect(() => {
    if (selectedSearchHit && selectedSearchHit.id === selectedMessageId) {
      return;
    }
    if (selectedMessageId === null && filteredMessages.length > 0) {
      setSelectedMessageId(filteredMessages[0].id);
      return;
    }
    if (
      selectedMessageId !== null &&
      !filteredMessages.some((message) => message.id === selectedMessageId)
    ) {
      setSelectedMessageId(filteredMessages[0]?.id ?? null);
    }
  }, [filteredMessages, selectedMessageId, selectedSearchHit]);

  const inActiveInbox = useMemo(() => {
    if (selectedMessageId === null) return false;
    return messageList.some((message) => message.id === selectedMessageId);
  }, [messageList, selectedMessageId]);

  const selectedMessageDetailQuery = useQuery({
    queryKey: ["mail", "message", selectedMessageId],
    queryFn: () =>
      apiFetch<ApiEnvelope & { message?: InboxMessage }>(
        `/api/v1/mail/messages/${encodeURIComponent(String(selectedMessageId ?? ""))}`
      ),
    enabled:
      selectedMessageId !== null &&
      !inActiveInbox &&
      selectedSearchHit?.id === selectedMessageId,
    retry: false,
  });

  const selectedMessage = useMemo(() => {
    if (selectedMessageId === null) return null;
    const fromInbox = messageList.find((message) => message.id === selectedMessageId);
    if (fromInbox) return fromInbox;
    const fromDetail = selectedMessageDetailQuery.data?.message;
    if (fromDetail && fromDetail.id === selectedMessageId) {
      return fromDetail;
    }
    if (selectedSearchHit && selectedSearchHit.id === selectedMessageId) {
      return {
        id: selectedSearchHit.id,
        subject: selectedSearchHit.subject,
        from: selectedSearchHit.from,
        created_ts: selectedSearchHit.created_ts,
        thread_id: selectedSearchHit.thread_id,
        importance: selectedSearchHit.importance,
        ack_required: selectedSearchHit.ack_required,
      } satisfies InboxMessage;
    }
    return null;
  }, [
    messageList,
    selectedMessageDetailQuery.data?.message,
    selectedMessageId,
    selectedSearchHit,
  ]);

  const threadSummaryQuery = useQuery({
    queryKey: ["mail", "thread", selectedMessage?.thread_id],
    queryFn: () =>
      apiFetch<ThreadSummaryResponse>(
        `/api/v1/mail/threads/${encodeURIComponent(
          selectedMessage?.thread_id ?? ""
        )}/summary`
      ),
    enabled: Boolean(selectedMessage?.thread_id),
  });

  const inboxUnreadCount = useMemo(() => {
    return messageList.filter((message) => !message.read_at).length;
  }, [messageList]);

  const ackRequiredCount = useMemo(() => {
    return messageList.filter((message) => isPendingAck(message)).length;
  }, [messageList]);

  const reservationGroups = useMemo(() => {
    const reservations = reservationsQuery.data?.reservations ?? [];
    const grouped = new Map<string, Reservation[]>();
    reservations.forEach((reservation) => {
      const key = reservation.path_pattern || "(unknown)";
      const list = grouped.get(key) ?? [];
      list.push(reservation);
      grouped.set(key, list);
    });

    return Array.from(grouped.entries()).map(([path, entries]) => {
      const agentSet = new Set(entries.map((entry) => entry.agent_name));
      const exclusive = entries.some((entry) => entry.exclusive);
      const earliestExpiry = entries
        .map((entry) => entry.expires_ts)
        .filter(Boolean)
        .sort()[0];
      return {
        path,
        entries,
        agents: Array.from(agentSet),
        exclusive,
        earliestExpiry,
      };
    });
  }, [reservationsQuery.data]);

  const conflictMap = useMemo(() => {
    const conflicts = conflictsQuery.data?.conflicts ?? [];
    const map = new Map<string, ReservationConflict>();
    conflicts.forEach((conflict) => {
      map.set(conflict.path, conflict);
    });
    return map;
  }, [conflictsQuery.data]);

  const handleMarkRead = useCallback(async () => {
    if (!selectedMessageId || !agentName) return;
    setActionBusy((prev) => ({ ...prev, read: true }));
    try {
      if (process.env.NODE_ENV === "development") {
        console.log("[Mail] Mark read", { selectedMessageId, agentName });
      }
      await apiFetch<ApiEnvelope>(
        `/api/v1/mail/messages/${selectedMessageId}/read?agent_name=${encodeURIComponent(
          agentName
        )}`,
        { method: "POST" }
      );
      queryClient.invalidateQueries({ queryKey: ["mail", "inbox"] });
      setStatusNotice({ type: "success", message: "Marked as read." });
    } catch (error) {
      setStatusNotice({ type: "error", message: getErrorMessage(error) });
    } finally {
      setActionBusy((prev) => ({ ...prev, read: false }));
    }
  }, [agentName, queryClient, selectedMessageId, setStatusNotice]);

  const handleAck = useCallback(async () => {
    if (!selectedMessageId || !agentName) return;
    setActionBusy((prev) => ({ ...prev, ack: true }));
    try {
      if (process.env.NODE_ENV === "development") {
        console.log("[Mail] Acknowledge", { selectedMessageId, agentName });
      }
      await apiFetch<ApiEnvelope>(
        `/api/v1/mail/messages/${selectedMessageId}/ack?agent_name=${encodeURIComponent(
          agentName
        )}`,
        { method: "POST" }
      );
      queryClient.invalidateQueries({ queryKey: ["mail", "inbox"] });
      setStatusNotice({ type: "success", message: "Acknowledged." });
    } catch (error) {
      setStatusNotice({ type: "error", message: getErrorMessage(error) });
    } finally {
      setActionBusy((prev) => ({ ...prev, ack: false }));
    }
  }, [agentName, queryClient, selectedMessageId, setStatusNotice]);

  const handleReply = useCallback(async () => {
    if (!selectedMessageId || !agentName) return;
    if (!replyBody.trim()) {
      setStatusNotice({ type: "error", message: "Reply body is empty." });
      return;
    }

    setActionBusy((prev) => ({ ...prev, reply: true }));
    try {
      if (process.env.NODE_ENV === "development") {
        console.log("[Mail] Reply", { selectedMessageId, agentName });
      }
      await apiFetch<ApiEnvelope>(
        `/api/v1/mail/messages/${selectedMessageId}/reply`,
        {
          method: "POST",
          body: JSON.stringify({
            sender_name: agentName,
            body_md: replyBody,
          }),
        }
      );
      setReplyBody("");
      queryClient.invalidateQueries({ queryKey: ["mail", "inbox"] });
      queryClient.invalidateQueries({ queryKey: ["mail", "thread"] });
      setStatusNotice({ type: "success", message: "Reply sent." });
    } catch (error) {
      setStatusNotice({ type: "error", message: getErrorMessage(error) });
    } finally {
      setActionBusy((prev) => ({ ...prev, reply: false }));
    }
  }, [
    agentName,
    queryClient,
    replyBody,
    selectedMessageId,
    setStatusNotice,
  ]);

  const handleSearchSubmit = useCallback(
    (event: React.FormEvent) => {
      event.preventDefault();
      setSubmittedSearch(searchInput.trim());
    },
    [searchInput]
  );

  const handleRenewReservation = useCallback(
    async (entry: Reservation) => {
      setReservationBusyId(entry.id);
      try {
        await apiFetch<ApiEnvelope>(
          `/api/v1/reservations/${encodeURIComponent(String(entry.id))}/renew`,
          {
            method: "POST",
            body: JSON.stringify({
              agent_name: entry.agent_name,
              extend_seconds: 1800,
            }),
          }
        );
        void queryClient.invalidateQueries({ queryKey: ["reservations"] });
        setStatusNotice({
          type: "success",
          message: `Renewed reservation #${entry.id} (+30m).`,
        });
      } catch (error) {
        setStatusNotice({ type: "error", message: getErrorMessage(error) });
      } finally {
        setReservationBusyId(null);
      }
    },
    [queryClient, setStatusNotice]
  );

  const handleReleaseReservation = useCallback(
    async (entry: Reservation) => {
      setReservationBusyId(entry.id);
      try {
        await apiFetch<ApiEnvelope>(
          `/api/v1/reservations/${encodeURIComponent(String(entry.id))}/release?agent_name=${encodeURIComponent(
            entry.agent_name
          )}`,
          { method: "POST" }
        );
        void queryClient.invalidateQueries({ queryKey: ["reservations"] });
        setStatusNotice({
          type: "success",
          message: `Released reservation #${entry.id}.`,
        });
      } catch (error) {
        setStatusNotice({ type: "error", message: getErrorMessage(error) });
      } finally {
        setReservationBusyId(null);
      }
    },
    [queryClient, setStatusNotice]
  );

  const handleForceReleaseReservation = useCallback(
    async (entry: Reservation) => {
      setReservationBusyId(entry.id);
      try {
        await apiFetch<ApiEnvelope>(
          `/api/v1/reservations/${encodeURIComponent(String(entry.id))}/force-release`,
          {
            method: "POST",
            body: JSON.stringify({
              agent_name: agentName || entry.agent_name,
              note: "Operator force-release via Web Cockpit",
              notify_previous: true,
            }),
          }
        );
        setConfirmForceReleaseId((prev) => (prev === entry.id ? null : prev));
        void queryClient.invalidateQueries({ queryKey: ["reservations"] });
        setStatusNotice({
          type: "success",
          message: `Force-released reservation #${entry.id}.`,
        });
      } catch (error) {
        setStatusNotice({ type: "error", message: getErrorMessage(error) });
      } finally {
        setReservationBusyId(null);
      }
    },
    [agentName, queryClient, setStatusNotice]
  );

  const handleComposeSubmit = useCallback(
    async (event: React.FormEvent) => {
      event.preventDefault();
      const sender = agentName.trim();
      const recipients = composeTo
        .split(",")
        .map((item) => item.trim())
        .filter(Boolean);
      const subject = composeSubject.trim();
      const body = composeBody.trim();
      if (!sender || recipients.length === 0 || !subject || !body) {
        setStatusNotice({
          type: "error",
          message: "Sender agent, at least one recipient, subject, and body are required.",
        });
        return;
      }
      setActionBusy((prev) => ({ ...prev, compose: true }));
      try {
        await apiFetch<ApiEnvelope>("/api/v1/mail/messages", {
          method: "POST",
          body: JSON.stringify({
            sender_name: sender,
            to: recipients,
            subject,
            body_md: body,
            importance: composeImportance,
            ack_required: composeAckRequired,
            ...(composeThreadId.trim() ? { thread_id: composeThreadId.trim() } : {}),
          }),
        });
        setComposeTo("");
        setComposeSubject("");
        setComposeBody("");
        setComposeThreadId("");
        setComposeImportance("normal");
        setComposeAckRequired(false);
        setComposeOpen(false);
        void queryClient.invalidateQueries({ queryKey: ["mail"] });
        setStatusNotice({
          type: "success",
          message: `Sent message "${subject}" to ${recipients.join(", ")}.`,
        });
      } catch (error) {
        setStatusNotice({ type: "error", message: getErrorMessage(error) });
      } finally {
        setActionBusy((prev) => ({ ...prev, compose: false }));
      }
    },
    [
      agentName,
      composeAckRequired,
      composeBody,
      composeImportance,
      composeSubject,
      composeThreadId,
      composeTo,
      queryClient,
      setStatusNotice,
    ]
  );

  const handleAcquireReservationSubmit = useCallback(
    async (event: React.FormEvent) => {
      event.preventDefault();
      const holder = agentName.trim();
      const paths = reservePaths
        .split(/[\n,]/)
        .map((item) => item.trim())
        .filter(Boolean);
      const ttl = parseInt(reserveTTL, 10);
      if (!holder || paths.length === 0) {
        setStatusNotice({
          type: "error",
          message: "Active agent and at least one file path/glob are required.",
        });
        return;
      }
      setActionBusy((prev) => ({ ...prev, reserve: true }));
      try {
        await apiFetch<ApiEnvelope>("/api/v1/reservations", {
          method: "POST",
          body: JSON.stringify({
            agent_name: holder,
            paths,
            ttl_seconds: Number.isFinite(ttl) && ttl > 0 ? ttl : 3600,
            exclusive: reserveExclusive,
            ...(reserveReason.trim() ? { reason: reserveReason.trim() } : {}),
          }),
        });
        setReservePaths("");
        setReserveReason("");
        setReserveOpen(false);
        void queryClient.invalidateQueries({ queryKey: ["reservations"] });
        setStatusNotice({
          type: "success",
          message: `Reserved ${paths.length} path${paths.length === 1 ? "" : "s"} for ${holder}.`,
        });
      } catch (error) {
        setStatusNotice({ type: "error", message: getErrorMessage(error) });
      } finally {
        setActionBusy((prev) => ({ ...prev, reserve: false }));
      }
    },
    [agentName, queryClient, reserveExclusive, reservePaths, reserveReason, reserveTTL, setStatusNotice]
  );

  const connectionError =
    agentsQuery.error ??
    inboxQuery.error ??
    reservationsQuery.error ??
    conflictsQuery.error ??
    threadSummaryQuery.error;

  return (
    <div className="space-y-8">
      <div className="flex flex-col gap-4 lg:flex-row lg:items-start lg:justify-between">
        <div>
          <h1 className="text-2xl font-semibold text-gray-900 dark:text-white">
            Mail
          </h1>
          <p className="text-sm text-gray-500 dark:text-gray-400">
            Inbox, threads, and file reservations for Agent Mail.
          </p>
        </div>
        <div className="flex flex-col gap-3 sm:flex-row sm:items-center">
          <div>
            <label className="block text-xs font-medium uppercase tracking-wide text-gray-500 dark:text-gray-400">
              Active Agent
            </label>
            <input
              list="mail-agents"
              value={agentName}
              onChange={(event) => {
                setSelectedSearchHit(null);
                setSelectedMessageId(null);
                setAgentName(event.target.value);
              }}
              placeholder="Select agent..."
              className="mt-1 w-56 rounded-md border border-gray-200 dark:border-gray-700 bg-white dark:bg-gray-900 px-3 py-2 text-sm text-gray-900 dark:text-white"
            />
            <datalist id="mail-agents">
              {(agentsQuery.data?.agents ?? []).map((agent) => (
                <option
                  key={agent.id != null ? `${agent.id}-${agent.name}` : agent.name}
                  value={agent.name}
                />
              ))}
            </datalist>
          </div>
          <div className="rounded-md border border-gray-200 dark:border-gray-700 bg-white dark:bg-gray-800 px-3 py-2 text-xs text-gray-500 dark:text-gray-400">
            <div>
              {messageList.length} messages · {inboxUnreadCount} unread
            </div>
            <div>{ackRequiredCount} require ack</div>
          </div>
          <div className="flex flex-wrap gap-2">
            <button
              type="button"
              onClick={() => setComposeOpen((prev) => !prev)}
              className="px-3 py-2 rounded-md text-xs font-medium bg-blue-600 text-white hover:bg-blue-700"
            >
              {composeOpen ? "Close Compose" : "Compose Message"}
            </button>
            <button
              type="button"
              onClick={() => setReserveOpen((prev) => !prev)}
              className="px-3 py-2 rounded-md text-xs font-medium border border-gray-300 dark:border-gray-600 bg-white dark:bg-gray-800 text-gray-800 dark:text-gray-100 hover:bg-gray-50 dark:hover:bg-gray-700"
            >
              {reserveOpen ? "Close Reserve" : "Acquire Reservation"}
            </button>
          </div>
        </div>
      </div>

      {composeOpen && (
        <section
          aria-label="Compose Agent Mail Message"
          className="rounded-md border border-blue-200 dark:border-blue-800 bg-white dark:bg-gray-800 p-4 space-y-3"
        >
          <div className="flex items-center justify-between">
            <h2 className="text-base font-semibold text-gray-900 dark:text-white">
              Compose Message
            </h2>
            <span className="text-xs text-gray-500 dark:text-gray-400">
              POST <code className="font-mono">/api/v1/mail/messages</code>
            </span>
          </div>
          <form onSubmit={handleComposeSubmit} className="space-y-3">
            <div className="grid gap-3 sm:grid-cols-2">
              <div>
                <label
                  htmlFor="compose-to"
                  className="block text-xs font-medium text-gray-700 dark:text-gray-300 mb-1"
                >
                  Recipients (comma-separated)
                </label>
                <input
                  id="compose-to"
                  value={composeTo}
                  onChange={(event) => setComposeTo(event.target.value)}
                  placeholder="GreenCastle, BlueLake"
                  className="w-full rounded-md border border-gray-200 dark:border-gray-700 bg-white dark:bg-gray-900 px-3 py-1.5 text-sm text-gray-900 dark:text-white"
                />
              </div>
              <div>
                <label
                  htmlFor="compose-thread"
                  className="block text-xs font-medium text-gray-700 dark:text-gray-300 mb-1"
                >
                  Thread ID (optional)
                </label>
                <input
                  id="compose-thread"
                  value={composeThreadId}
                  onChange={(event) => setComposeThreadId(event.target.value)}
                  placeholder="bd-123"
                  className="w-full rounded-md border border-gray-200 dark:border-gray-700 bg-white dark:bg-gray-900 px-3 py-1.5 text-sm text-gray-900 dark:text-white"
                />
              </div>
            </div>
            <div className="grid gap-3 sm:grid-cols-3">
              <div className="sm:col-span-2">
                <label
                  htmlFor="compose-subject"
                  className="block text-xs font-medium text-gray-700 dark:text-gray-300 mb-1"
                >
                  Subject
                </label>
                <input
                  id="compose-subject"
                  value={composeSubject}
                  onChange={(event) => setComposeSubject(event.target.value)}
                  placeholder="Coordinate file edits"
                  className="w-full rounded-md border border-gray-200 dark:border-gray-700 bg-white dark:bg-gray-900 px-3 py-1.5 text-sm text-gray-900 dark:text-white"
                />
              </div>
              <div>
                <label
                  htmlFor="compose-importance"
                  className="block text-xs font-medium text-gray-700 dark:text-gray-300 mb-1"
                >
                  Importance
                </label>
                <select
                  id="compose-importance"
                  value={composeImportance}
                  onChange={(event) =>
                    setComposeImportance(
                      event.target.value as "normal" | "high" | "urgent"
                    )
                  }
                  className="w-full rounded-md border border-gray-200 dark:border-gray-700 bg-white dark:bg-gray-900 px-3 py-1.5 text-sm text-gray-900 dark:text-white"
                >
                  <option value="normal">normal</option>
                  <option value="high">high</option>
                  <option value="urgent">urgent</option>
                </select>
              </div>
            </div>
            <div>
              <label
                htmlFor="compose-body"
                className="block text-xs font-medium text-gray-700 dark:text-gray-300 mb-1"
              >
                Body (Markdown)
              </label>
              <textarea
                id="compose-body"
                rows={3}
                value={composeBody}
                onChange={(event) => setComposeBody(event.target.value)}
                placeholder="Write message body..."
                className="w-full rounded-md border border-gray-200 dark:border-gray-700 bg-white dark:bg-gray-900 px-3 py-1.5 text-sm text-gray-900 dark:text-white"
              />
            </div>
            <div className="flex flex-wrap items-center justify-between gap-2">
              <label className="flex items-center gap-2 text-xs text-gray-700 dark:text-gray-300">
                <input
                  type="checkbox"
                  checked={composeAckRequired}
                  onChange={(event) => setComposeAckRequired(event.target.checked)}
                />
                <span>Require acknowledgement</span>
              </label>
              <div className="flex gap-2">
                <button
                  type="button"
                  onClick={() => setComposeOpen(false)}
                  className="px-3 py-1.5 rounded-md text-xs font-medium border border-gray-200 dark:border-gray-700 text-gray-700 dark:text-gray-200"
                >
                  Cancel
                </button>
                <button
                  type="submit"
                  disabled={actionBusy.compose}
                  className="px-3 py-1.5 rounded-md text-xs font-medium bg-blue-600 text-white hover:bg-blue-700 disabled:opacity-50"
                >
                  {actionBusy.compose ? "Sending…" : "Send Message"}
                </button>
              </div>
            </div>
          </form>
        </section>
      )}

      {reserveOpen && (
        <section
          aria-label="Acquire File Reservation"
          className="rounded-md border border-emerald-200 dark:border-emerald-800 bg-white dark:bg-gray-800 p-4 space-y-3"
        >
          <div className="flex items-center justify-between">
            <h2 className="text-base font-semibold text-gray-900 dark:text-white">
              Acquire File Reservation
            </h2>
            <span className="text-xs text-gray-500 dark:text-gray-400">
              POST <code className="font-mono">/api/v1/reservations</code>
            </span>
          </div>
          <form onSubmit={handleAcquireReservationSubmit} className="space-y-3">
            <div>
              <label
                htmlFor="reserve-paths"
                className="block text-xs font-medium text-gray-700 dark:text-gray-300 mb-1"
              >
                File Paths / Globs (comma or newline separated)
              </label>
              <textarea
                id="reserve-paths"
                rows={2}
                value={reservePaths}
                onChange={(event) => setReservePaths(event.target.value)}
                placeholder="internal/serve/**, web/src/app/(dashboard)/mail/**"
                className="w-full rounded-md border border-gray-200 dark:border-gray-700 bg-white dark:bg-gray-900 px-3 py-1.5 font-mono text-xs text-gray-900 dark:text-white"
              />
            </div>
            <div className="grid gap-3 sm:grid-cols-3">
              <div>
                <label
                  htmlFor="reserve-ttl"
                  className="block text-xs font-medium text-gray-700 dark:text-gray-300 mb-1"
                >
                  TTL (seconds)
                </label>
                <input
                  id="reserve-ttl"
                  type="number"
                  min={60}
                  value={reserveTTL}
                  onChange={(event) => setReserveTTL(event.target.value)}
                  className="w-full rounded-md border border-gray-200 dark:border-gray-700 bg-white dark:bg-gray-900 px-3 py-1.5 text-sm text-gray-900 dark:text-white"
                />
              </div>
              <div className="sm:col-span-2">
                <label
                  htmlFor="reserve-reason"
                  className="block text-xs font-medium text-gray-700 dark:text-gray-300 mb-1"
                >
                  Reason (optional)
                </label>
                <input
                  id="reserve-reason"
                  value={reserveReason}
                  onChange={(event) => setReserveReason(event.target.value)}
                  placeholder="Editing mail UI for bd-rc2"
                  className="w-full rounded-md border border-gray-200 dark:border-gray-700 bg-white dark:bg-gray-900 px-3 py-1.5 text-sm text-gray-900 dark:text-white"
                />
              </div>
            </div>
            <div className="flex flex-wrap items-center justify-between gap-2">
              <label className="flex items-center gap-2 text-xs text-gray-700 dark:text-gray-300">
                <input
                  type="checkbox"
                  checked={reserveExclusive}
                  onChange={(event) => setReserveExclusive(event.target.checked)}
                />
                <span>Exclusive write lock</span>
              </label>
              <div className="flex gap-2">
                <button
                  type="button"
                  onClick={() => setReserveOpen(false)}
                  className="px-3 py-1.5 rounded-md text-xs font-medium border border-gray-200 dark:border-gray-700 text-gray-700 dark:text-gray-200"
                >
                  Cancel
                </button>
                <button
                  type="submit"
                  disabled={actionBusy.reserve}
                  className="px-3 py-1.5 rounded-md text-xs font-medium bg-emerald-600 text-white hover:bg-emerald-700 disabled:opacity-50"
                >
                  {actionBusy.reserve ? "Reserving…" : "Reserve Paths"}
                </button>
              </div>
            </div>
          </form>
        </section>
      )}

      {connectionError && (
        <div className="p-4 bg-red-50 dark:bg-red-900/20 border border-red-200 dark:border-red-800 rounded-md">
          <p className="text-sm text-red-700 dark:text-red-400">
            Mail error: {getErrorMessage(connectionError)}
          </p>
        </div>
      )}

      {notice && (
        <div
          className={`p-3 rounded-md border text-sm ${
            notice.type === "success"
              ? "bg-green-50 border-green-200 text-green-700 dark:bg-green-900/20 dark:border-green-800 dark:text-green-300"
              : "bg-red-50 border-red-200 text-red-700 dark:bg-red-900/20 dark:border-red-800 dark:text-red-300"
          }`}
        >
          {notice.message}
        </div>
      )}

      {/* Cross-Thread Mail Search */}
      <section className="rounded-md border border-gray-200 dark:border-gray-700 bg-white dark:bg-gray-800 p-4 space-y-3">
        <div className="flex flex-col sm:flex-row sm:items-center sm:justify-between gap-2">
          <div>
            <h2 className="text-base font-semibold text-gray-900 dark:text-white">
              Cross-Thread Mail Search
            </h2>
            <p className="text-xs text-gray-500 dark:text-gray-400">
              Search subjects, threads, and bodies across the Agent Mail archive.
            </p>
          </div>
          {submittedSearch && (
            <span className="text-xs text-gray-500 dark:text-gray-400">
              {searchQuery.data?.count ?? 0} match{(searchQuery.data?.count ?? 0) === 1 ? "" : "es"} for &ldquo;{submittedSearch}&rdquo;
            </span>
          )}
        </div>

        <form onSubmit={handleSearchSubmit} className="flex flex-wrap gap-2">
          <input
            aria-label="Search Agent Mail"
            value={searchInput}
            onChange={(event) => setSearchInput(event.target.value)}
            placeholder="Search by bead ID, thread, or keyword..."
            className="flex-1 min-w-[14rem] rounded-md border border-gray-200 dark:border-gray-700 bg-white dark:bg-gray-900 px-3 py-1.5 text-sm text-gray-900 dark:text-white"
          />
          <button
            type="submit"
            disabled={!searchInput.trim() || searchQuery.isFetching}
            className="px-3 py-1.5 rounded-md text-xs font-medium bg-blue-600 text-white hover:bg-blue-700 disabled:opacity-50"
          >
            {searchQuery.isFetching ? "Searching…" : "Search Mail"}
          </button>
          {submittedSearch && (
            <button
              type="button"
              onClick={() => {
                setSearchInput("");
                setSubmittedSearch("");
              }}
              className="px-3 py-1.5 rounded-md text-xs font-medium border border-gray-200 dark:border-gray-700 text-gray-700 dark:text-gray-200 hover:bg-gray-50 dark:hover:bg-gray-700"
            >
              Clear
            </button>
          )}
        </form>

        {searchQuery.error && (
          <div className="rounded border border-red-200 bg-red-50 px-3 py-2 text-xs text-red-700 dark:border-red-800 dark:bg-red-900/20 dark:text-red-300">
            {getErrorMessage(searchQuery.error)}
          </div>
        )}

        {submittedSearch && !searchQuery.isFetching && !searchQuery.error && (searchQuery.data?.results?.length ?? 0) === 0 && (
          <div className="text-xs text-gray-500 dark:text-gray-400">
            No archived mail matched &ldquo;{submittedSearch}&rdquo;.
          </div>
        )}

        {(searchQuery.data?.results?.length ?? 0) > 0 && (
          <div className="grid gap-2 sm:grid-cols-2">
            {searchQuery.data?.results.map((hit) => (
              <button
                key={hit.id}
                type="button"
                onClick={() => {
                  const inFilteredInbox = filteredMessages.some((m) => m.id === hit.id);
                  setSelectedSearchHit(inFilteredInbox ? null : hit);
                  setSelectedMessageId(hit.id);
                }}
                className="text-left rounded border border-gray-200 dark:border-gray-700 bg-gray-50/70 dark:bg-gray-900/40 px-3 py-2 hover:border-blue-400 transition-colors"
              >
                <div className="flex items-center justify-between gap-2">
                  <span className="text-xs font-semibold text-gray-900 dark:text-white truncate">
                    {hit.subject}
                  </span>
                  <span className={`px-2 py-0.5 rounded-full text-[11px] ${importanceBadge(hit.importance)}`}>
                    {hit.importance}
                  </span>
                </div>
                <div className="mt-1 text-[11px] text-gray-500 dark:text-gray-400">
                  From {hit.from} · Thread {hit.thread_id || "—"} · {formatShortDate(hit.created_ts)}
                </div>
              </button>
            ))}
          </div>
        )}
      </section>

      <div className="grid gap-6 lg:grid-cols-[minmax(0,1fr)_minmax(0,1.2fr)]">
        <section className="space-y-4">
          <div className="flex items-center justify-between">
            <div>
              <h2 className="text-lg font-semibold text-gray-900 dark:text-white">
                Inbox
              </h2>
              <p className="text-xs text-gray-500 dark:text-gray-400">
                Filter by importance or ack requirements.
              </p>
            </div>
            <div className="flex items-center gap-2">
              <select
                value={importanceFilter}
                onChange={(event) =>
                  setImportanceFilter(event.target.value as ImportanceFilter)
                }
                className="rounded-md border border-gray-200 dark:border-gray-700 bg-white dark:bg-gray-900 px-2 py-1 text-xs text-gray-700 dark:text-gray-200"
              >
                <option value="all">All</option>
                <option value="normal">Normal</option>
                <option value="high">High</option>
                <option value="urgent">Urgent</option>
              </select>
              <label className="flex items-center gap-2 text-xs text-gray-600 dark:text-gray-300">
                <input
                  type="checkbox"
                  checked={ackOnly}
                  onChange={(event) => setAckOnly(event.target.checked)}
                />
                Ack only
              </label>
            </div>
          </div>

          {!agentName && (
            <div className="p-4 rounded-md border border-dashed border-gray-300 dark:border-gray-700 text-sm text-gray-500 dark:text-gray-400">
              Select an agent to load their inbox.
            </div>
          )}

          {agentName && inboxQuery.isLoading && (
            <div className="flex items-center justify-center h-40">
              <div className="animate-spin h-8 w-8 border-4 border-blue-500 border-t-transparent rounded-full" />
            </div>
          )}

          {agentName && !inboxQuery.isLoading && filteredMessages.length === 0 && (
            <div className="p-4 rounded-md border border-gray-200 dark:border-gray-700 text-sm text-gray-500 dark:text-gray-400">
              No messages match the current filters.
            </div>
          )}

          {filteredMessages.length > 0 && (
            <div className="space-y-2">
              {filteredMessages.map((message) => {
                const isSelected = message.id === selectedMessageId;
                const unread = !message.read_at;
                return (
                  <button
                    key={message.id}
                    type="button"
                    onClick={() => {
                      setSelectedSearchHit(null);
                      setSelectedMessageId(message.id);
                    }}
                    className={`w-full text-left rounded-md border px-3 py-3 transition-colors ${
                      isSelected
                        ? "border-blue-400 bg-blue-50 dark:bg-blue-900/20"
                        : "border-gray-200 dark:border-gray-700 bg-white dark:bg-gray-800 hover:border-blue-300"
                    }`}
                  >
                    <div className="flex items-start justify-between gap-3">
                      <div>
                        <div
                          className={`text-sm ${
                            unread
                              ? "font-semibold text-gray-900 dark:text-white"
                              : "text-gray-700 dark:text-gray-200"
                          }`}
                        >
                          {message.subject}
                        </div>
                        <div className="mt-1 text-xs text-gray-500 dark:text-gray-400">
                          From {message.from} · {formatShortDate(message.created_ts)}
                        </div>
                      </div>
                      <div className="flex flex-col items-end gap-2">
                        <span
                          className={`px-2 py-0.5 rounded-full text-xs ${importanceBadge(
                            message.importance
                          )}`}
                        >
                          {message.importance}
                        </span>
                        {isPendingAck(message) && (
                          <span className="text-[10px] uppercase text-red-500">
                            Ack required
                          </span>
                        )}
                        {message.ack_required && message.acknowledged_at && (
                          <span className="text-[10px] uppercase text-emerald-600 dark:text-emerald-400">
                            Acknowledged
                          </span>
                        )}
                      </div>
                    </div>
                  </button>
                );
              })}
            </div>
          )}
        </section>

        <section className="space-y-4">
          <div>
            <h2 className="text-lg font-semibold text-gray-900 dark:text-white">
              Thread
            </h2>
            <p className="text-xs text-gray-500 dark:text-gray-400">
              Message detail and reply controls.
            </p>
          </div>

          {!selectedMessage && (
            <div className="p-4 rounded-md border border-gray-200 dark:border-gray-700 text-sm text-gray-500 dark:text-gray-400">
              Select a message to view details.
            </div>
          )}

          {selectedMessage && (
            <div className="space-y-4">
              <div className="rounded-md border border-gray-200 dark:border-gray-700 bg-white dark:bg-gray-800 p-4 space-y-3">
                <div className="flex items-start justify-between gap-4">
                  <div>
                    <h3 className="text-lg font-semibold text-gray-900 dark:text-white">
                      {selectedMessage.subject}
                    </h3>
                    <p className="text-xs text-gray-500 dark:text-gray-400">
                      From {selectedMessage.from} · {formatTimestamp(selectedMessage.created_ts)}
                    </p>
                  </div>
                  <div className="flex flex-col items-end gap-2">
                    <span
                      className={`px-2 py-0.5 rounded-full text-xs ${importanceBadge(
                        selectedMessage.importance
                      )}`}
                    >
                      {selectedMessage.importance}
                    </span>
                    {inActiveInbox && isPendingAck(selectedMessage) && (
                      <span className="text-[10px] uppercase text-red-500">
                        Ack required
                      </span>
                    )}
                    {inActiveInbox && selectedMessage.ack_required && selectedMessage.acknowledged_at && (
                      <span className="text-[10px] uppercase text-emerald-600 dark:text-emerald-400">
                        Acknowledged
                      </span>
                    )}
                  </div>
                </div>

                <div className="text-xs text-gray-500 dark:text-gray-400 space-y-1">
                  <div>Recipients: Available in message threads and replies.</div>
                  <div>Thread: {selectedMessage.thread_id || "—"}</div>
                  <div>
                    Read:{" "}
                    {!inActiveInbox
                      ? "Not in selected inbox"
                      : selectedMessage.read_at
                        ? formatTimestamp(selectedMessage.read_at)
                        : "Unread"}
                  </div>
                  <div>
                    Acknowledged:{" "}
                    {!inActiveInbox
                      ? "Not in selected inbox"
                      : selectedMessage.acknowledged_at
                        ? formatTimestamp(selectedMessage.acknowledged_at)
                        : selectedMessage.ack_required
                          ? "Pending"
                          : "Not required"}
                  </div>
                </div>

                <div className="flex flex-wrap gap-2">
                  <button
                    type="button"
                    onClick={handleMarkRead}
                    disabled={!agentName || !inActiveInbox || actionBusy.read}
                    title={
                      !inActiveInbox
                        ? "Select a recipient agent whose inbox contains this message to mark read"
                        : undefined
                    }
                    className="px-3 py-1.5 rounded-md text-xs font-medium border border-gray-200 dark:border-gray-700 text-gray-700 dark:text-gray-200 hover:bg-gray-50 dark:hover:bg-gray-700 disabled:opacity-50"
                  >
                    Mark read
                  </button>
                  <button
                    type="button"
                    onClick={handleAck}
                    disabled={!agentName || !inActiveInbox || actionBusy.ack || !isPendingAck(selectedMessage)}
                    title={
                      !inActiveInbox
                        ? "Select a recipient agent whose inbox contains this message to acknowledge"
                        : undefined
                    }
                    className="px-3 py-1.5 rounded-md text-xs font-medium border border-red-200 text-red-600 dark:border-red-700 dark:text-red-300 hover:bg-red-50 dark:hover:bg-red-900/20 disabled:opacity-50"
                  >
                    {inActiveInbox && selectedMessage.acknowledged_at ? "Acknowledged" : "Acknowledge"}
                  </button>
                </div>

                <div className="border-t border-gray-200 dark:border-gray-700 pt-3">
                  <div className="text-xs font-semibold text-gray-500 dark:text-gray-400 uppercase">
                    Body
                  </div>
                  <div className="mt-2 whitespace-pre-wrap text-sm text-gray-800 dark:text-gray-100">
                    {!inActiveInbox && selectedMessageDetailQuery.isLoading ? (
                      <span className="text-gray-500 dark:text-gray-400">
                        Loading archived message body...
                      </span>
                    ) : !inActiveInbox && selectedMessageDetailQuery.error ? (
                      <span className="text-amber-700 dark:text-amber-300">
                        Could not load archived message body:{" "}
                        {getErrorMessage(selectedMessageDetailQuery.error)}
                      </span>
                    ) : (
                      selectedMessage.body_md || "No body content available."
                    )}
                  </div>
                </div>
              </div>

              <div className="rounded-md border border-gray-200 dark:border-gray-700 bg-white dark:bg-gray-800 p-4 space-y-3">
                <div className="text-sm font-semibold text-gray-900 dark:text-white">
                  Reply
                </div>
                <textarea
                  value={replyBody}
                  onChange={(event) => setReplyBody(event.target.value)}
                  rows={4}
                  placeholder="Write a reply..."
                  className="w-full rounded-md border border-gray-200 dark:border-gray-700 bg-white dark:bg-gray-900 px-3 py-2 text-sm text-gray-900 dark:text-white"
                />
                <div className="flex items-center justify-between">
                  <span className="text-xs text-gray-500 dark:text-gray-400">
                    Reply will go to original sender unless you specify recipients
                    in Agent Mail.
                  </span>
                  <button
                    type="button"
                    onClick={handleReply}
                    disabled={!agentName || actionBusy.reply}
                    className="px-3 py-1.5 rounded-md text-xs font-medium bg-blue-600 text-white hover:bg-blue-700 disabled:opacity-50"
                  >
                    Send Reply
                  </button>
                </div>
              </div>

              <div className="rounded-md border border-gray-200 dark:border-gray-700 bg-white dark:bg-gray-800 p-4 space-y-2">
                <div className="text-sm font-semibold text-gray-900 dark:text-white">
                  Thread Summary
                </div>
                {selectedMessage.thread_id ? (
                  threadSummaryQuery.isLoading ? (
                    <div className="text-sm text-gray-500 dark:text-gray-400">
                      Loading summary...
                    </div>
                  ) : threadSummaryQuery.data?.summary ? (
                    <div className="space-y-2 text-sm text-gray-700 dark:text-gray-200">
                      <div>
                        <span className="font-semibold">Participants:</span>{" "}
                        {(threadSummaryQuery.data.summary.participants ?? []).join(
                          ", "
                        ) || "—"}
                      </div>
                      <div>
                        <span className="font-semibold">Key points:</span>{" "}
                        {(threadSummaryQuery.data.summary.key_points ?? [])
                          .length > 0
                          ? (
                              threadSummaryQuery.data.summary.key_points ?? []
                            ).join(" · ")
                          : "—"}
                      </div>
                      <div>
                        <span className="font-semibold">Action items:</span>{" "}
                        {(threadSummaryQuery.data.summary.action_items ?? [])
                          .length > 0
                          ? (
                              threadSummaryQuery.data.summary.action_items ?? []
                            ).join(" · ")
                          : "—"}
                      </div>
                    </div>
                  ) : (
                    <div className="text-sm text-gray-500 dark:text-gray-400">
                      No summary available yet.
                    </div>
                  )
                ) : (
                  <div className="text-sm text-gray-500 dark:text-gray-400">
                    This message is not part of a thread.
                  </div>
                )}
              </div>
            </div>
          )}
        </section>
      </div>

      <section className="space-y-4">
        <div className="flex items-center justify-between">
          <div>
            <h2 className="text-lg font-semibold text-gray-900 dark:text-white">
              Reservation Map
            </h2>
            <p className="text-xs text-gray-500 dark:text-gray-400">
              Active file reservations grouped by path.
            </p>
          </div>
          <div className="text-xs text-gray-500 dark:text-gray-400">
            {reservationsQuery.data?.count ?? 0} active reservations
          </div>
        </div>

        {reservationsQuery.isLoading && (
          <div className="flex items-center justify-center h-32">
            <div className="animate-spin h-8 w-8 border-4 border-blue-500 border-t-transparent rounded-full" />
          </div>
        )}

        {!reservationsQuery.isLoading && reservationGroups.length === 0 && (
          <div className="p-4 rounded-md border border-gray-200 dark:border-gray-700 text-sm text-gray-500 dark:text-gray-400">
            No active reservations.
          </div>
        )}

        {reservationGroups.length > 0 && (
          <div className="grid gap-3 lg:grid-cols-2">
            {reservationGroups.map((group) => {
              const conflict = conflictMap.get(group.path);
              const multiHolder = group.agents.length > 1;
              const highlight = Boolean(conflict);

              return (
                <div
                  key={group.path}
                  className={`rounded-md border p-4 space-y-2 ${
                    highlight
                      ? "border-red-300 bg-red-50 dark:border-red-700 dark:bg-red-900/20"
                      : "border-gray-200 dark:border-gray-700 bg-white dark:bg-gray-800"
                  }`}
                >
                  <div className="flex items-start justify-between gap-3">
                    <div>
                      <div className="font-medium text-sm text-gray-900 dark:text-white">
                        {group.path}
                      </div>
                      <div className="text-xs text-gray-500 dark:text-gray-400">
                        {group.exclusive ? "Exclusive" : "Shared"} · {" "}
                        {group.entries.length} reservation
                        {group.entries.length !== 1 ? "s" : ""}
                      </div>
                    </div>
                    <div className="flex flex-col items-end gap-1">
                      {highlight && (
                        <span className="px-2 py-0.5 rounded-full text-[10px] uppercase bg-red-100 text-red-700 dark:bg-red-900/30 dark:text-red-300">
                          Conflict
                        </span>
                      )}
                      {!highlight && multiHolder && (
                        <span className="px-2 py-0.5 rounded-full text-[10px] uppercase bg-yellow-100 text-yellow-700 dark:bg-yellow-900/30 dark:text-yellow-300">
                          Multi-holder
                        </span>
                      )}
                    </div>
                  </div>

                  <div className="text-xs text-gray-500 dark:text-gray-400">
                    Agents: {group.agents.join(", ") || "—"}
                  </div>

                  {group.earliestExpiry && (
                    <div className="text-xs text-gray-500 dark:text-gray-400">
                      Earliest expiry: {formatTimestamp(group.earliestExpiry)}
                    </div>
                  )}

                  {conflict && (
                    <div className="text-xs text-red-600 dark:text-red-300">
                      Conflict holders: {conflict.holders.join(", ")}
                    </div>
                  )}

                  <div className="text-xs text-gray-500 dark:text-gray-400">
                    Reasons: {group.entries
                      .map((entry) => entry.reason)
                      .filter(Boolean)
                      .join(" · ") || "—"}
                  </div>

                  <div className="space-y-1.5 border-t border-gray-200 dark:border-gray-700 pt-2">
                    {group.entries.map((entry) => {
                      const isBusy = reservationBusyId === entry.id;
                      const isConfirmingForce = confirmForceReleaseId === entry.id;
                      return (
                        <div
                          key={entry.id}
                          className="flex flex-wrap items-center justify-between gap-2 text-xs"
                        >
                          <span className="font-mono text-gray-600 dark:text-gray-300">
                            #{entry.id} · {entry.agent_name}
                          </span>
                          <div className="flex flex-wrap items-center gap-1.5">
                            <button
                              type="button"
                              disabled={isBusy}
                              aria-label={`Renew reservation ${entry.id}`}
                              onClick={() => void handleRenewReservation(entry)}
                              className="rounded border border-gray-300 dark:border-gray-600 px-2 py-0.5 text-[11px] font-medium text-gray-700 dark:text-gray-200 hover:bg-gray-100 dark:hover:bg-gray-700 disabled:opacity-50"
                            >
                              Renew (+30m)
                            </button>
                            <button
                              type="button"
                              disabled={isBusy}
                              aria-label={`Release reservation ${entry.id}`}
                              onClick={() => void handleReleaseReservation(entry)}
                              className="rounded border border-amber-300 dark:border-amber-700 px-2 py-0.5 text-[11px] font-medium text-amber-800 dark:text-amber-300 hover:bg-amber-50 dark:hover:bg-amber-900/20 disabled:opacity-50"
                            >
                              Release
                            </button>
                            {!isConfirmingForce ? (
                              <button
                                type="button"
                                disabled={isBusy}
                                aria-label={`Force release reservation ${entry.id}`}
                                onClick={() => setConfirmForceReleaseId(entry.id)}
                                className="rounded border border-red-300 dark:border-red-700 px-2 py-0.5 text-[11px] font-medium text-red-700 dark:text-red-300 hover:bg-red-50 dark:hover:bg-red-900/20 disabled:opacity-50"
                              >
                                Force Release
                              </button>
                            ) : (
                              <span className="inline-flex items-center gap-1">
                                <button
                                  type="button"
                                  disabled={isBusy}
                                  aria-label={`Confirm force release reservation ${entry.id}`}
                                  onClick={() => void handleForceReleaseReservation(entry)}
                                  className="rounded bg-red-600 px-2 py-0.5 text-[11px] font-medium text-white hover:bg-red-700 disabled:opacity-50"
                                >
                                  Confirm Force
                                </button>
                                <button
                                  type="button"
                                  onClick={() => setConfirmForceReleaseId(null)}
                                  className="text-[11px] text-gray-500 dark:text-gray-400 hover:underline"
                                >
                                  Cancel
                                </button>
                              </span>
                            )}
                          </div>
                        </div>
                      );
                    })}
                  </div>
                </div>
              );
            })}
          </div>
        )}
      </section>

      <MailContactsPanel selectedAgentName={agentName} />
    </div>
  );
}
