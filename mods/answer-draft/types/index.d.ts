declare module 'claude-code' {
  interface PluginState {
    'answer-draft': {
      mark: StateFamily<{ step: number; kind: string; at: string; note: string }[]>
    }
  }
}
export {}
