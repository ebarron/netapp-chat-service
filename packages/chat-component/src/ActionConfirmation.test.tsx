import { render, screen, fireEvent } from '../test-utils';
import { ActionConfirmation } from './ActionConfirmation';
import { vi, describe, it, expect } from 'vitest';
import type { PendingApproval } from './useChatPanel';

describe('ActionConfirmation', () => {
  const mockApproval: PendingApproval = {
    approvalId: 'test-1',
    capability: 'harvest',
    tool: 'metrics_query',
    params: { query: 'volume_capacity' },
    description: 'harvest → metrics_query',
  };

  const onApprove = vi.fn();
  const onDeny = vi.fn();

  it('renders nothing when approval is null', () => {
    render(
      <ActionConfirmation approval={null} onApprove={onApprove} onDeny={onDeny} />
    );
    expect(screen.queryByRole('dialog')).toBeNull();
  });

  it('renders dialog with approval details', () => {
    render(
      <ActionConfirmation approval={mockApproval} onApprove={onApprove} onDeny={onDeny} />
    );
    expect(screen.getByText('Review tool action')).toBeDefined();
    expect(screen.getByText('harvest')).toBeDefined();
    expect(screen.getByText('metrics_query')).toBeDefined();
  });

  it('renders parameters as JSON', () => {
    render(
      <ActionConfirmation approval={mockApproval} onApprove={onApprove} onDeny={onDeny} />
    );
    expect(screen.getByText(/"query": "volume_capacity"/)).toBeDefined();
  });

  it('calls onApprove when Approve action is clicked', () => {
    render(
      <ActionConfirmation approval={mockApproval} onApprove={onApprove} onDeny={onDeny} />
    );
    fireEvent.click(screen.getByRole('button', { name: 'Approve action' }));
    expect(onApprove).toHaveBeenCalledOnce();
  });

  it('calls onDeny when Cancel is clicked', () => {
    render(
      <ActionConfirmation approval={mockApproval} onApprove={onApprove} onDeny={onDeny} />
    );
    fireEvent.click(screen.getByText('Cancel'));
    expect(onDeny).toHaveBeenCalledOnce();
  });

  it('shows known operation and target, with an explicit verb', () => {
    render(
      <ActionConfirmation approval={{
        ...mockApproval, serverId: 'eseries', originalTool: 'modify_volume',
        details: { action: 'Delete volume', target: 'fixture-volume-1 on fixture-array-1', destructive_hint: true },
      }} onApprove={onApprove} onDeny={onDeny} />
    );
    expect(screen.getByRole('dialog', { name: 'Delete volume fixture-volume-1 on fixture-array-1' })).toBeVisible();
    expect(screen.getByRole('button', { name: 'Delete volume' })).toBeVisible();
    expect(screen.getByText('eseries')).toBeVisible();
  });

  it('does not present a hint as a known operation or a failed attempt as success', () => {
    render(
      <ActionConfirmation approval={{ ...mockApproval, details: { destructive_hint: true } }}
        onApprove={onApprove} onDeny={onDeny} error="Could not confirm your decision." />
    );
    expect(screen.getByRole('dialog', { name: 'Review potentially destructive action' })).toBeVisible();
    expect(screen.getByRole('alert')).toHaveTextContent('Could not confirm your decision.');
    expect(screen.getByRole('button', { name: 'Approve action' })).toBeEnabled();
    expect(screen.getByRole('button', { name: 'Cancel' })).toBeEnabled();
  });
});
