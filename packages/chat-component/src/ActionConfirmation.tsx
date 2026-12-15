import { useRef, type KeyboardEvent } from 'react';
import { Modal, Text, Group, Button, Code, Stack, Badge } from '@mantine/core';
import { IconAlertTriangle } from '@tabler/icons-react';
import type { PendingApproval } from './useChatPanel';

interface ActionConfirmationProps {
  approval: PendingApproval | null;
  onApprove: () => void;
  onDeny: () => void;
  submitting?: boolean;
  error?: string;
  onStop?: () => void;
}

/**
 * ActionConfirmation renders the approval dialog for tool calls
 * in Ask mode.
 * Design ref: docs/chatbot-design-spec.md §6.5
 */
export function ActionConfirmation({ approval, onApprove, onDeny, submitting, error, onStop }: ActionConfirmationProps) {
  const spaceDown = useRef<HTMLButtonElement | null>(null);
  if (!approval) return null;
  const { action, target, destructive_hint: destructive } = approval.details ?? {};
  const heading = action
    ? [action, target].filter(Boolean).join(' ')
    : destructive ? 'Review potentially destructive action' : 'Review tool action';
  const onKeyDown = (event: KeyboardEvent<HTMLButtonElement>) => {
    if (event.key !== 'Enter' && event.key !== ' ') return;
    if (event.repeat) event.preventDefault();
    else if (event.key === ' ') spaceDown.current = event.currentTarget;
  };
  const onKeyUp = (event: KeyboardEvent<HTMLButtonElement>) => {
    if (event.key !== ' ') return;
    if (spaceDown.current !== event.currentTarget) event.preventDefault();
    spaceDown.current = null;
  };

  return (
    <Modal
      opened
      onClose={() => {}}
      withCloseButton={false}
      closeOnEscape={false}
      closeOnClickOutside={false}
      title={
        <Group gap="xs">
          <IconAlertTriangle aria-hidden size={18} color="var(--mantine-color-yellow-6)" />
          <Text fw={600}>{heading}</Text>
        </Group>
      }
      centered
      size="md"
    >
      <Stack gap="sm">
        {!action && destructive && (
          <Text fz="sm">This tool may make destructive changes. Review the target and parameters before continuing.</Text>
        )}
        {!action && target && (
          <Text fz="sm">Target: {target}</Text>
        )}
        {approval.serverId && (
          <Group gap="xs">
            <Text fz="sm" fw={500}>Server:</Text>
            <Code>{approval.serverId}</Code>
          </Group>
        )}

        <Group gap="xs">
          <Text fz="sm" fw={500}>
            Capability:
          </Text>
          <Badge size="sm" variant="light">
            {approval.capability}
          </Badge>
        </Group>

        <Group gap="xs">
          <Text fz="sm" fw={500}>
            Tool:
          </Text>
          <Code>{approval.originalTool || approval.tool}</Code>
        </Group>

        {(approval.params !== undefined) && (
          <div>
            <Text fz="sm" fw={500} mb={4}>
              Parameters:
            </Text>
            <Code block>{JSON.stringify(approval.params, null, 2)}</Code>
          </div>
        )}

        {(approval.ended || error) && (
          <Text role="alert" c="red" fz="sm">
            {approval.ended ? 'This approval request ended. No decision has been confirmed here.' : error}
          </Text>
        )}
        <Group justify="flex-end" mt="md">
          {!!onStop && !approval.ended && (error || submitting) && (
            <Button type="button" variant="subtle" onClick={onStop}>Stop this turn</Button>
          )}
          <Button type="button" data-autofocus variant="default" onClick={onDeny}
            disabled={submitting} onKeyDown={onKeyDown} onKeyUp={onKeyUp} onBlur={() => { spaceDown.current = null; }}>
            {approval.ended ? 'Dismiss' : 'Cancel'}
          </Button>
          {!approval.ended && (
            <Button type="button" color={destructive ? 'red' : 'blue'} onClick={onApprove}
              loading={submitting} onKeyDown={onKeyDown} onKeyUp={onKeyUp} onBlur={() => { spaceDown.current = null; }}>
              {action || 'Approve action'}
            </Button>
          )}
        </Group>
      </Stack>
    </Modal>
  );
}
