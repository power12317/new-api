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
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { useState } from 'react'
import { useTranslation } from 'react-i18next'

import { ErrorState } from '@/components/error-state'
import { LoadingState } from '@/components/loading-state'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Combobox } from '@/components/ui/combobox'
import { Input } from '@/components/ui/input'
import { NativeSelect, NativeSelectOption } from '@/components/ui/native-select'
import { Switch } from '@/components/ui/switch'

import { getModelReasoning, setModelReasoning } from '../api'
import { modelsQueryKeys } from '../lib'
import type { Model } from '../types'

export function ModelReasoningPanel(props: { model: Model }) {
  const { t } = useTranslation()
  const [selection, setSelection] = useState('')
  const name = props.model.name_rule === 0 ? props.model.model_name : selection
  return (
    <div className='min-h-0 flex-1 space-y-4 overflow-auto p-4'>
      {props.model.name_rule !== 0 && (
        <Combobox
          aria-label={t('Select model')}
          placeholder={t('Select model')}
          options={(props.model.matched_models ?? []).map((value) => ({
            label: value,
            value,
          }))}
          value={selection}
          onValueChange={(value) => setSelection(value ?? '')}
        />
      )}
      {name && <EffortSettings key={name} name={name} />}
    </div>
  )
}

function EffortSettings(props: { name: string }) {
  const { t } = useTranslation()
  const client = useQueryClient()
  const [custom, setCustom] = useState<string>()
  const query = useQuery({
    queryKey: [...modelsQueryKeys.all, 'reasoning', props.name],
    queryFn: () => getModelReasoning(props.name),
  })
  const mutation = useMutation({
    mutationFn: setModelReasoning,
    onSuccess: async () => {
      await Promise.all([
        client.invalidateQueries({ queryKey: modelsQueryKeys.all }),
        client.invalidateQueries({ queryKey: ['playground-models'] }),
      ])
    },
    meta: { errorToast: false },
  })
  if (query.isPending) return <LoadingState />
  if (query.isError) {
    return (
      <ErrorState
        title={t('Failed to load')}
        onRetry={() => void query.refetch()}
      />
    )
  }
  const settings = query.data
  const raw = custom ?? settings.supported_efforts.join(', ')
  const supported = settings.custom
    ? [
        ...new Set(
          raw
            .trim()
            .toLowerCase()
            .split(/[,\s]+/)
            .filter(Boolean)
        ),
      ]
    : settings.supported_efforts
  const invalid =
    supported.length > 64 ||
    supported.some((value) => !/^[a-z0-9][a-z0-9_-]{0,63}$/.test(value))
  const disabled = settings.disabled_efforts
  const allowed = supported.filter((value) => !disabled.includes(value))
  const mappings = new Map(Object.entries(settings.effort_mapping ?? {}))
  const targets = new Set(mappings.values())
  const choices = [...new Set([...supported, ...disabled, ...mappings.keys()])]
  const availableTargets = allowed.filter(
    (level) =>
      !mappings.has(level) && level !== 'ultra' && level !== 'persistent'
  )
  const pending = mutation.isPending
  return (
    <>
      <div className='flex flex-wrap items-center justify-between gap-2'>
        <h3 className='me-auto min-w-0 truncate font-medium' title={props.name}>
          {props.name}
        </h3>
        <Button
          size='sm'
          variant='outline'
          disabled={!mappings.size || pending}
          onClick={() =>
            mutation.mutate({ model_name: props.name, mappings_only: true })
          }
        >
          {t('Clear effort mappings')}
        </Button>
        <Button
          size='sm'
          variant='outline'
          disabled={!disabled.length || pending}
          onClick={() => mutation.mutate({ model_name: props.name })}
        >
          {t('Enable all levels')}
        </Button>
      </div>
      <p className='text-muted-foreground text-sm'>
        {t(
          'Changes apply immediately to all channels. Keep at least one level enabled.'
        )}
      </p>
      <p className='text-muted-foreground text-sm'>
        {t(
          'Mapped levels stay selectable. Remove a mapping before disabling either level.'
        )}
      </p>
      {settings.custom && (
        <label className='grid gap-2 text-sm'>
          {t(
            'Enter supported levels separated by commas before changing a switch.'
          )}
          <Input
            value={raw}
            disabled={pending}
            aria-invalid={invalid}
            placeholder='low, medium, high, xhigh, max'
            onChange={(event) => setCustom(event.target.value)}
          />
          {invalid && (
            <span className='text-destructive'>{t('Invalid parameters')}</span>
          )}
        </label>
      )}
      {choices.length > 0 && (
        <div className='divide-y rounded-lg border'>
          {choices.map((effort) => {
            const enabled = !disabled.includes(effort)
            const mapped = mappings.get(effort)
            const options = availableTargets.filter((level) => level !== effort)
            if (mapped && !options.includes(mapped)) options.push(mapped)
            return (
              <div
                key={effort}
                className='flex flex-wrap items-center gap-2 px-3 py-3'
              >
                <span className='min-w-0 truncate font-mono text-sm'>
                  {effort}
                </span>
                {settings.default_effort === effort && (
                  <Badge variant='secondary'>{t('Default')}</Badge>
                )}
                <NativeSelect
                  className='ms-auto max-w-full sm:w-48'
                  aria-label={t('Map {{effort}} to', { effort })}
                  value={mapped ?? ''}
                  disabled={
                    pending ||
                    invalid ||
                    !enabled ||
                    targets.has(effort) ||
                    !options.length
                  }
                  onChange={(event) =>
                    mutation.mutate({
                      model_name: props.name,
                      effort,
                      map_to: event.target.value,
                      supported_efforts: settings.custom
                        ? supported
                        : undefined,
                    })
                  }
                >
                  <NativeSelectOption value=''>
                    {t('Default')}
                  </NativeSelectOption>
                  {options.map((target) => (
                    <NativeSelectOption key={target} value={target}>
                      {effort} → {target}
                    </NativeSelectOption>
                  ))}
                </NativeSelect>
                <Switch
                  aria-label={effort}
                  checked={enabled}
                  disabled={
                    pending ||
                    invalid ||
                    Boolean(mapped) ||
                    targets.has(effort) ||
                    (enabled && allowed.length <= 1)
                  }
                  onCheckedChange={(checked) =>
                    mutation.mutate({
                      model_name: props.name,
                      effort,
                      enabled: checked,
                      supported_efforts: settings.custom
                        ? supported
                        : undefined,
                    })
                  }
                />
              </div>
            )
          })}
        </div>
      )}
      {mutation.isError && (
        <p role='alert' className='text-destructive text-sm'>
          {t('Save failed')} · {mutation.error.message}
        </p>
      )}
      {allowed.length > 0 && (
        <div className='flex flex-wrap items-center gap-2 text-sm'>
          {t('Allowed')}
          {allowed.map((value) => (
            <Badge key={value} variant='secondary'>
              {value}
            </Badge>
          ))}
        </div>
      )}
      {disabled.length > 0 && allowed.length > 0 && (
        <div className='bg-muted/50 space-y-1 rounded-lg p-3 text-sm'>
          <h4 className='font-medium'>{t('Preview')}</h4>
          <p className='text-muted-foreground break-words'>
            {t(
              'Reasoning effort {{effort}} is disabled for {{model}}. Available levels are {{levels}}.',
              {
                effort: disabled[0],
                model: props.name,
                levels: allowed.join(', '),
              }
            )}
          </p>
        </div>
      )}
    </>
  )
}
