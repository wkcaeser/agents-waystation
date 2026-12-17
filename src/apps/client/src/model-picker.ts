import type { AwCatalogOption } from './services/aw-client'

function modelPresentation(option: AwCatalogOption): { group: string; label: string } {
  const label = option.label || option.value
  const group = typeof option.group === 'string' ? option.group.trim() : ''
  if (group) return { group, label }

  // Older DSH connectors publish the provider as part of the model label.
  const separator = label.indexOf(' · ')
  if (separator > 0) return { group: label.slice(0, separator).trim(), label: label.slice(separator + 3) || option.value }
  return { group: '', label }
}

export function modelPickerLabel(option: AwCatalogOption): string {
  return modelPresentation(option).label
}

export function modelPickerGroups(options: readonly AwCatalogOption[], query: string): Array<{
  title: string
  options: AwCatalogOption[]
}> {
  const tokens = query.trim().toLocaleLowerCase().split(/\s+/).filter(Boolean)
  const groups = new Map<string, AwCatalogOption[]>()
  for (const option of options) {
    const { group } = modelPresentation(option)
    // Keep the connector's initial group order even if its first option is filtered out.
    if (!groups.has(group)) groups.set(group, [])
    const haystack = `${option.label} ${option.value} ${group} ${option.description ?? ''}`.toLocaleLowerCase()
    if (tokens.every((token) => haystack.includes(token))) groups.get(group)!.push(option)
  }
  return Array.from(groups, ([title, options]) => ({ title, options })).filter(({ options }) => options.length > 0)
}
