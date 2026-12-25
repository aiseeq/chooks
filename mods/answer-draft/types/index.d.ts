declare module 'claude-code' {
  interface PluginState {
    'answer-draft': {
      frame: StateFamily<{ step: string; kind: string; at: string; note: string }[]>
      open: { id: string; step: string; since: number; then?: string; ended?: boolean } | null
      waiting: { id: string; step: string }[]
    }
  }
}
export {}
