/*
Copyright (C) 2023-2026 QuantumNous

This program is free software: you can redistribute it and/or modify
it under the terms of the GNU Affero General Public License as
published by the Free Software Foundation, either version 3 of the
License, or (at your option) any later version.

This program is distributed in the hope that it will be useful,
but WITHOUT ANY WARRANTY; without even the implied warranty of
MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
GNU Affero General Public License for more details.

You should have received a copy of the GNU Affero General Public License
along with this program. If not, see <https://www.gnu.org/licenses/>.

For commercial licensing, please contact support@quantumnous.com
*/
import { Trash2 } from 'lucide-react'
import { useMemo, useState } from 'react'
import { useTranslation } from 'react-i18next'

import { Dialog } from '@/components/dialog'
import { Button } from '@/components/ui/button'
import { Combobox } from '@/components/ui/combobox'
import { Input } from '@/components/ui/input'
import { usePricingQuery } from '@/features/pricing/hooks/use-pricing-data'
import {
  parseTiersFromExpr,
  splitBillingExprAndRequestRules,
} from '@/features/pricing/lib/billing-expr'
import { getTaskEnumFields } from '@/features/pricing/lib/task-expr'
import { getTaskPricingDisplayTiers } from '@/features/pricing/lib/task-matrix-display'
import {
  taskPriceLabel,
  taskEnumLabel,
} from '@/features/pricing/lib/task-price-display'
import type {
  ModelDiscount as Discount,
  PricingModel,
} from '@/features/pricing/types'

import {
  type ModelPricingEntry,
  useCanEditModelPricing,
  useModelPricing,
} from './api'

export type ModelDiscounts = Record<string, Discount>
export type GroupModelRatios = Record<string, Record<string, ModelDiscounts>>

type Props = {
  title: string
  scope: string
  rules: ModelDiscounts
  models?: string[]
  group?: string
  onChange: (rules: ModelDiscounts) => void
}

// Keep partially typed percentages until Apply. Empty fields inherit.
type Draft = { mode: string; ratio: string; values: Record<string, string> }

function mapValues<T, U>(values: Record<string, T>, convert: (value: T) => U) {
  return Object.fromEntries(
    Object.entries(values).map(([key, value]) => [key, convert(value)])
  )
}

function percentage(value: number) {
  return String(Number((value * 100).toPrecision(15)))
}

function toDraft({ dimension, ratio, values }: Discount): Draft {
  const mode = values ? 'tier' : 'flat'
  return {
    mode: dimension ? `field/${dimension}` : mode,
    ratio: ratio === undefined ? '' : percentage(ratio),
    values: mapValues(values ?? {}, percentage),
  }
}

function validPercent(value: string) {
  return value === '' || (Number(value) > 0 && Number(value) <= 100)
}

function toRules(draft: Record<string, Draft>): ModelDiscounts | null {
  const rules: ModelDiscounts = Object.create(null)
  for (const [name, { mode, ratio, values }] of Object.entries(draft)) {
    const entered = Object.entries(values).filter(([, value]) => value !== '')
    if (!ratio && !entered.length) return null
    if (!validPercent(ratio) || entered.some(([, v]) => !validPercent(v))) {
      return null
    }
    const rule: Discount = {}
    if (ratio) rule.ratio = Number(ratio) / 100
    if (entered.length) {
      rule.values = Object.fromEntries(
        entered.map(([key, v]) => [key, Number(v) / 100])
      )
      if (mode.startsWith('field/')) rule.dimension = mode.slice(6)
    }
    rules[name] = rule
  }
  return rules
}

// Only offer conditions recognized by the same parsers as model pricing.
// The saved reference is the enum key or literal tier name, never its position.
function pricingConditions(
  entry: ModelPricingEntry | PricingModel | undefined,
  language: string
) {
  const dimensions = new Map<
    string,
    { label: string; options: Map<string, string> }
  >()
  const tiers = new Map<string, string>()
  if (!entry) return dimensions
  function collect(
    expr: unknown,
    schema?: PricingModel['billing_usage_schema']
  ) {
    if (typeof expr !== 'string' || !expr) return
    const tasks = getTaskPricingDisplayTiers(expr, schema)
    for (const tier of tasks.length
      ? tasks
      : parseTiersFromExpr(splitBillingExprAndRequestRules(expr).billingExpr)) {
      if (tier.label) tiers.set(tier.label, tier.label)
    }
    const fields = new Set(
      tasks.flatMap((tier) => tier.conditions.map((c) => c.field))
    )
    for (const [field, definition] of getTaskEnumFields(schema)) {
      if (!fields.has(field)) continue
      const key = `field/${field}`
      const options = dimensions.get(key)?.options ?? new Map<string, string>()
      for (const value of definition.enum ?? []) {
        options.set(value, taskEnumLabel(definition, value, language))
      }
      dimensions.set(key, {
        label: taskPriceLabel(definition.description, field, language),
        options,
      })
    }
  }
  if ('effective' in entry) {
    collect(entry.effective['billing_setting.billing_expr'], entry.usage_schema)
    for (const variant of entry.plugin_variants ?? []) {
      if (!variant.stale && variant.compatible) {
        collect(variant.effective, variant.usage_schema)
      }
    }
  } else {
    for (const source of [entry, ...(entry.billing_plugin_variants ?? [])]) {
      collect(source.billing_expr, source.billing_usage_schema)
    }
  }
  if (tiers.size) dimensions.set('tier', { label: '', options: tiers })
  return dimensions
}

export function ModelDiscountEditor(props: Props) {
  const [draft, setDraft] = useState<Record<string, Draft> | null>(null)
  const open = draft !== null
  const { t } = useTranslation()
  // Operators can use conditions already visible to them in the model catalogue.
  const publicOnly = !useCanEditModelPricing() && !!props.models
  const settings = useModelPricing([], open && !publicOnly, props.group)
  const catalogue = usePricingQuery(open && publicOnly)
  const pricing = publicOnly ? catalogue : settings
  const rows = publicOnly ? catalogue.data?.data : settings.data?.entries
  const entries = useMemo(() => {
    const sources = open ? rows : undefined
    return new Map(sources?.map((entry) => [entry.model_name, entry] as const))
  }, [open, rows])
  const close = () => setDraft(null)
  const names = props.models ?? [...entries.keys()]
  const options = draft
    ? names
        .filter((name) => !Object.hasOwn(draft, name))
        .map((name) => ({ value: name, label: name }))
    : []
  const rules = draft && toRules(draft)
  return (
    <Dialog
      trigger={
        <Button type='button' size='sm' variant='outline'>
          {props.title} ({Object.keys(props.rules).length})
        </Button>
      }
      open={open}
      onOpenChange={(show) =>
        setDraft(show ? mapValues(props.rules, toDraft) : null)
      }
      title={props.title}
      description={props.scope}
      bodyClassName='space-y-4'
      footer={
        <>
          <Button type='button' variant='outline' onClick={close}>
            {t('Cancel')}
          </Button>
          <Button
            type='button'
            disabled={!rules}
            onClick={() => {
              if (!rules) return
              props.onChange(rules)
              close()
            }}
          >
            {t('Apply')}
          </Button>
        </>
      }
    >
      <p className='text-muted-foreground text-sm'>
        {t(
          'Enter a percentage of the list price. Leave blank to inherit. Discounts do not stack.'
        )}
      </p>
      <Combobox
        options={options}
        value={null}
        className='w-full'
        placeholder={t('Select model')}
        aria-label={t('Select model')}
        onValueChange={(name: string | null) => {
          if (name && draft && !Object.hasOwn(draft, name)) {
            setDraft({ [name]: toDraft({}), ...draft })
          }
        }}
      />
      {pricing.isLoading && <p role='status'>{t('Loading...')}</p>}
      {pricing.isError && (
        <p role='alert'>{t('Failed to load model pricing')}</p>
      )}
      {Object.entries(draft ?? {}).map(([name, item]) => (
        <DiscountRow
          key={name}
          name={name}
          item={item}
          entry={entries.get(name)}
          pricingLoaded={pricing.isSuccess}
          onChange={(next) => {
            const updated = { ...draft }
            if (next) updated[name] = next
            else delete updated[name]
            setDraft(updated)
          }}
        />
      ))}
      {draft && !rules && (
        <p className='text-destructive text-sm' role='alert'>
          {t(
            'Enter at least one percentage above 0 and up to 100 for each model.'
          )}
        </p>
      )}
    </Dialog>
  )
}

function DiscountRow(props: {
  name: string
  item: Draft
  entry?: ModelPricingEntry | PricingModel
  pricingLoaded: boolean
  onChange: (next: Draft | null) => void
}) {
  const { t, i18n } = useTranslation()
  const language = i18n.resolvedLanguage || i18n.language
  const dimensions = useMemo(
    () => pricingConditions(props.entry, language),
    [props.entry, language]
  )
  const item = props.item
  const modes = [{ value: 'flat', label: t('Uniform discount') }]
  for (const [value, { label }] of dimensions) {
    modes.push({ value, label: label || t('Billing tier') })
  }
  if (!modes.some((mode) => mode.value === item.mode)) {
    modes.push({
      value: item.mode,
      label: item.mode.slice(6) || t('Billing tier'),
    })
  }
  const options = dimensions.get(item.mode)?.options
  const stale = Object.keys(item.values).filter((key) => !options?.has(key))
  const input = (label: string, value: string, key?: string) => (
    <label key={key ?? ''} className='flex min-w-0 items-center gap-2 text-sm'>
      <span className='flex-1 wrap-anywhere'>{label}</span>
      <Input
        type='number'
        inputMode='decimal'
        step='any'
        min={0}
        max={100}
        placeholder='—'
        className='w-24'
        value={value}
        aria-label={label}
        aria-invalid={!validPercent(value)}
        onChange={(e) => {
          const next = e.target.value
          props.onChange(
            key === undefined
              ? { ...item, ratio: next }
              : { ...item, values: { ...item.values, [key]: next } }
          )
        }}
      />
      %
    </label>
  )
  return (
    <section className='space-y-3 rounded-lg border p-3'>
      <div className='flex items-center justify-between gap-2'>
        <strong className='min-w-0 text-sm wrap-anywhere'>{props.name}</strong>
        <Button
          type='button'
          size='icon'
          variant='ghost'
          aria-label={`${t('Remove')} ${props.name}`}
          onClick={() => props.onChange(null)}
        >
          <Trash2 />
        </Button>
      </div>
      <Combobox
        aria-label={t('Discount')}
        className='w-full'
        options={modes}
        value={item.mode}
        onValueChange={(mode: string | null) => {
          if (mode && mode !== item.mode) {
            props.onChange({ ...item, mode, values: {} })
          }
        }}
      />
      {input(t('Model default'), item.ratio)}
      {props.pricingLoaded && stale.length > 0 && (
        <p role='alert' className='text-destructive text-sm'>
          {t(
            'Some conditions are no longer in model pricing. Check the saved discounts.'
          )}
        </p>
      )}
      {[...(options?.keys() ?? []), ...stale].map((key) =>
        input(options?.get(key) ?? key, item.values[key] ?? '', key)
      )}
    </section>
  )
}
