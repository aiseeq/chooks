declare module 'claude-code' {
  type AnswerDraftLine = { to: string; kind: string; at: string; note: string; isOwn?: boolean; isJoined?: boolean }
  interface PluginState {
    'answer-draft': {
      frame: StateFamily<{ step: string; kind?: string; to?: string; at: string; note: string; facts?: boolean; lines?: AnswerDraftLine[] }[]>
      open: { id: string; step: string; since: number; then?: string; ready?: { to: string; isNumbered?: boolean }[]; isMixed?: boolean } | null
      waiting: { id: string; step: string; drafts?: { to: string; line?: boolean; isNumbered?: boolean }[] }[]
      last: string
      done: { to: string; kind: string; note: string }[]
    }
  }
}
export {}
