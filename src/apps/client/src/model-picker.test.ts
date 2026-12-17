import { describe, expect, it } from 'vitest'
import { modelPickerGroups, modelPickerLabel } from './model-picker'

describe('the model picker', () => {
  const models = [
    { group: 'OpenAI', label: 'Sol · Extended', value: 'gpt-6.2-sol' },
    { label: 'DeepSeek · V4 Pro', value: 'deepseek/v4-pro' },
    { label: 'Local model', value: 'local/model' },
    { label: 'OpenAI · Astra', value: 'gpt-6.3-astra', description: 'Reasoning model' },
  ]

  it('combines interleaved provider entries across explicit and legacy catalogs', () => {
    expect(modelPickerGroups(models, '')).toEqual([
      { title: 'OpenAI', options: [models[0], models[3]] },
      { title: 'DeepSeek', options: [models[1]] },
      { title: '', options: [models[2]] },
    ])
    expect(modelPickerLabel(models[0]!)).toBe('Sol · Extended')
    expect(modelPickerLabel(models[1]!)).toBe('V4 Pro')
  })

  it('finds tokens across model IDs, group names and descriptions', () => {
    expect(modelPickerGroups(models, '  GPT-6.2   openAI ')).toEqual([{ title: 'OpenAI', options: [models[0]] }])
    expect(modelPickerGroups(models, 'gpt-6.3 reasoning')).toEqual([{ title: 'OpenAI', options: [models[3]] }])
    expect(modelPickerGroups(models, 'gpt-6.2 close')).toEqual([])
  })

  it('keeps providers in catalog order as results narrow', () => {
    expect(modelPickerGroups(models, 'pro').map(({ title }) => title)).toEqual(['DeepSeek'])
    expect(modelPickerGroups(models, 'model').map(({ title }) => title)).toEqual(['OpenAI', ''])
  })
})
