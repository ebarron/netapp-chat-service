import type { ChatMessage } from './useChatPanel';

export const APPROVAL_PROTOCOL = 'receipts-v1';
export const APPROVAL_REQUEST_TIMEOUT_MS = 10_000;

export interface ApprovalDetails {
  action?: string;
  target?: string;
  destructive_hint?: boolean;
}

/** A server-confirmed decision; this says nothing about tool execution. */
export interface ApprovalReceipt {
  approval_id: string;
  session_id: string;
  tool_call_id: string;
  server_id?: string;
  capability: string;
  tool: string;
  decision: 'approved' | 'denied';
  decided_at: string;
  actor?: string;
  details?: ApprovalDetails;
}

function safeText(value: unknown, limit: number): string | undefined {
  if (typeof value !== 'string' || value.length > limit * 2 ||
    Array.from(value).length > limit || /[\p{Cc}\p{Cf}\p{Zl}\p{Zp}]/u.test(value)) return;
  return value.trim() || undefined;
}

export function parseApprovalDetails(value: unknown): ApprovalDetails | undefined {
  if (!value || typeof value !== 'object') return;
  const data = value as Record<string, unknown>;
  return {
    action: safeText(data.action, 80),
    target: safeText(data.target, 240),
    destructive_hint: data.destructive_hint === true,
  };
}

export function parseApprovalReceipt(value: unknown, sessionId: string): ApprovalReceipt | undefined {
  if (!value || typeof value !== 'object') return;
  const data = value as Record<string, unknown>;
  const { approval_id, tool_call_id, capability, tool, decision, decided_at } = data;
  if (data.session_id !== sessionId || typeof approval_id !== 'string' || !approval_id ||
    typeof tool_call_id !== 'string' || typeof tool !== 'string' || typeof capability !== 'string' ||
    (decision !== 'approved' && decision !== 'denied') ||
    typeof decided_at !== 'string' || !Number.isFinite(Date.parse(decided_at))) return;
  // Select fields rather than spreading input: receipts never carry raw args.
  return {
    approval_id, session_id: sessionId, tool_call_id, capability, tool, decision, decided_at,
    actor: safeText(data.actor, 160),
    server_id: typeof data.server_id === 'string' ? data.server_id : undefined,
    details: parseApprovalDetails(data.details),
  };
}

export function mergeApprovalReceipt(messages: ChatMessage[], receipt: ApprovalReceipt, turnId?: string): ChatMessage[] {
  if (messages.some((message) => message.approvalReceipt?.approval_id === receipt.approval_id)) {
    return messages;
  }
  const entry: ChatMessage = {
    id: `approval:${receipt.approval_id}`,
    role: 'assistant',
    content: '',
    approvalReceipt: receipt,
  };
  // A POST response can race the SSE tool result; the decision stays a
  // separate transcript entry ahead of the trace for this exact call.
  const toolIndex = turnId ? messages.findIndex((message) => message.role === 'tool' &&
    message.toolTurnId === turnId && message.toolCallId === receipt.tool_call_id &&
    message.toolServerId === receipt.server_id) : -1;
  return toolIndex < 0 ? [...messages, entry] :
    [...messages.slice(0, toolIndex), entry, ...messages.slice(toolIndex)];
}

interface StoredHistory {
  sessionId?: string;
  receiptsSupported?: boolean;
  messages: ChatMessage[];
}

export function readChatHistory(key: string | undefined): StoredHistory {
  if (key) {
    try {
      const data = JSON.parse(sessionStorage.getItem(key) ?? 'null') as StoredHistory | null;
      if (data && typeof data.sessionId === 'string' && Array.isArray(data.messages)) {
        const sessionId = data.sessionId;
        const messages = data.messages.flatMap((message): ChatMessage[] => {
          if (!message || typeof message.id !== 'string' || typeof message.content !== 'string') return [];
          if (message.approvalReceipt) {
            const receipt = parseApprovalReceipt(message.approvalReceipt, sessionId);
            return receipt ? [{ id: `approval:${receipt.approval_id}`, content: '', role: 'assistant', approvalReceipt: receipt }] : [];
          }
          return message.role === 'user' || message.role === 'assistant'
            ? [{ id: message.id, role: message.role, content: message.content }] : [];
        });
        return { sessionId, receiptsSupported: data.receiptsSupported === true, messages };
      }
    } catch { /* Storage is optional; the live transcript still works. */ }
  }
  return { messages: [] };
}

export function storeChatHistory(key: string, data: StoredHistory) {
  try {
    if (!data.sessionId) {
      sessionStorage.removeItem(key);
      return;
    }
    // Session-local transcript only. Never persist pending requests, raw tool
    // arguments, tool results, or live Canvas controls.
    const messages = data.messages.flatMap((message): ChatMessage[] => {
      if (message.approvalReceipt) return [message];
      return (message.role === 'user' || message.role === 'assistant') && message.content
        ? [{ id: message.id, role: message.role, content: message.content }] : [];
    }).slice(-256);
    sessionStorage.setItem(key, JSON.stringify({ ...data, messages }));
  } catch { /* Storage quota or access is best-effort. */ }
}
