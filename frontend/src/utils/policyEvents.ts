// Spec 149: the SSE events `policy.changed` ({revision, source, label}) and
// `policy.proposal` ({id, state}), re-dispatched on window by the system store
// (administrator sessions only receive them).
export const POLICY_CHANGED_EVENT = 'mcpproxy:policy.changed'
export const POLICY_PROPOSAL_EVENT = 'mcpproxy:policy.proposal'
