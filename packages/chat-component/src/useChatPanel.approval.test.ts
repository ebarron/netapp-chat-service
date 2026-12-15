import { act, createMockChatAPI, renderHook, waitFor } from '../test-utils';
import { expect, it, vi } from 'vitest';
import { APPROVAL_PROTOCOL, APPROVAL_REQUEST_TIMEOUT_MS } from './approval';
import { useChatPanel } from './useChatPanel';

function controlledStream() {
  let writer!: ReadableStreamDefaultController<Uint8Array>;
  const response = new Response(new ReadableStream({
    start(controller) { writer = controller; },
  }));
  const encoder = new TextEncoder();
  return {
    response,
    send(name: string, data: object) {
      writer.enqueue(encoder.encode(`event: ${name}\ndata: ${JSON.stringify(data)}\n\n`));
    },
    done() {
      this.send('done', { session_id: 'session' });
      writer.close();
    },
  };
}

const prompt = {
  approval_protocol: APPROVAL_PROTOCOL, approval_id: 'approval', session_id: 'session',
  tool_call_id: 'call', server_id: 'eseries', capability: 'cap', tool: 'provider-id',
  original_tool: 'modify_volume',
};
const receipt = {
  approval_id: 'approval', session_id: 'session', tool_call_id: 'call', server_id: 'eseries',
  capability: 'cap', tool: 'modify_volume', decision: 'denied', decided_at: '2026-12-15T00:00:00Z',
};

it('allows one attempt, times out a legacy-style hanging transport, and ignores a late completion', async () => {
  const fixture = controlledStream();
  let lateReply!: (value: unknown) => void;
  const post = vi.fn()
    .mockImplementationOnce(() => new Promise((resolve) => { lateReply = resolve; }))
    .mockResolvedValueOnce({ receipt });
  const { result } = renderHook(() => useChatPanel(), {
    api: createMockChatAPI({ stream: vi.fn().mockResolvedValue(fixture.response), post }),
  });
  act(() => {
    void result.current.sendMessage('test');
    fixture.send('tool_approval_required', prompt);
  });
  await waitFor(() => expect(result.current.pendingApproval?.approvalId).toBe('approval'));

  vi.useFakeTimers();
  try {
    await act(async () => {
      void result.current.approveAction();
      void result.current.approveAction();
      void result.current.denyAction();
      await vi.advanceTimersByTimeAsync(APPROVAL_REQUEST_TIMEOUT_MS);
    });
  } finally {
    vi.useRealTimers();
  }
  expect(post).toHaveBeenCalledTimes(1);
  expect(post.mock.calls[0][2].aborted).toBe(true);
  expect(result.current.approvalError).toContain('timed out');
  expect(result.current.pendingApproval?.approvalId).toBe('approval');
  expect(result.current.messages.some((m) => m.approvalReceipt)).toBe(false);

  await act(async () => result.current.denyAction());
  expect(post).toHaveBeenCalledTimes(2);
  expect(result.current.pendingApproval).toBeNull();
  await act(async () => {
    lateReply({ receipt: { ...receipt, decision: 'approved' } });
    fixture.send('approval_decision', { approval_protocol: APPROVAL_PROTOCOL, receipt });
    fixture.done();
  });
  expect(result.current.messages.flatMap((m) => m.approvalReceipt ?? [])).toEqual([
    expect.objectContaining({ decision: 'denied' }),
  ]);
});

it('uses a matching conflict receipt without claiming the attempted decision succeeded', async () => {
  const fixture = controlledStream();
  const post = vi.fn().mockRejectedValue(new Error(JSON.stringify({
    message: 'a different decision was already recorded', receipt,
  })));
  const { result } = renderHook(() => useChatPanel(), {
    api: createMockChatAPI({ stream: vi.fn().mockResolvedValue(fixture.response), post }),
  });
  act(() => {
    void result.current.sendMessage('test');
    fixture.send('tool_approval_required', prompt);
  });
  await waitFor(() => expect(result.current.pendingApproval?.approvalId).toBe('approval'));
  await act(async () => result.current.approveAction());
  expect(result.current.pendingApproval).toBeNull();
  expect(result.current.messages.find((m) => m.approvalReceipt)?.approvalReceipt?.decision).toBe('denied');
  act(() => fixture.done());
});

it('correlates reversed results to the exact server and call, not the shared tool name', async () => {
  const fixture = controlledStream();
  const { result } = renderHook(() => useChatPanel(), {
    api: createMockChatAPI({ stream: vi.fn().mockResolvedValue(fixture.response) }),
  });
  await act(async () => {
    const turn = result.current.sendMessage('test');
    for (const [server_id, tool_call_id] of [['eseries', 'call-a'], ['eseries', 'call-b'], ['ontap', 'call-a']]) {
      fixture.send('tool_call', { tool: 'same-name', server_id, tool_call_id });
    }
    fixture.send('tool_result', { tool: 'same-name', server_id: 'eseries', tool_call_id: 'call-a', type: 'tool_error', error: 'failed A' });
    fixture.send('tool_result', { tool: 'same-name', server_id: 'ontap', tool_call_id: 'call-a', result: 'ONTAP A' });
    fixture.send('tool_result', { tool: 'same-name', server_id: 'eseries', tool_call_id: 'call-b', result: 'E-Series B' });
    fixture.done();
    await turn;
  });
  expect(result.current.messages.filter((m) => m.role === 'tool').map((m) => m.toolResult)).toEqual([
    'failed A', 'E-Series B', 'ONTAP A',
  ]);
});
