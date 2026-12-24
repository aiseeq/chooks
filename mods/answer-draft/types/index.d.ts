declare module 'claude-code' {
  interface PluginState {
    'answer-draft': {
      mark: StateFamily<{ step: string; kind: string; at: string; note: string }[]>
      open: { id: string; step: string; turnId: string; since: number } | null
    }
  }
}
export {}
