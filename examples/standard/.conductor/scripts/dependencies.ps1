function Get-ProjectStatuses {
    param($Project)
    $query = @'
query($owner:String!, $number:Int!, $field:String!, $after:String) {
  repositoryOwner(login:$owner) {
    ... on User { projectV2(number:$number) { ...ProjectItems } }
    ... on Organization { projectV2(number:$number) { ...ProjectItems } }
  }
}
fragment ProjectItems on ProjectV2 {
  field(name:$field) { __typename }
  items(first:100,after:$after) {
    pageInfo { hasNextPage endCursor }
    nodes { isArchived content { ... on Issue { id } }
      fieldValueByName(name:$field) { ... on ProjectV2ItemFieldSingleSelectValue { name } } }
  }
}
'@
    $values = @{}
    $vars = @{owner=$Project.owner;number=$Project.number;field=$Project.field;after=$null}
    $seen = @{}
    do {
        $project = (Invoke-Graph $query $vars).repositoryOwner.projectV2
        if (!$project -or $project.field.__typename -cne 'ProjectV2SingleSelectField' -or !$project.items.pageInfo) {
            throw 'Prerequisite Project Status could not be read'
        }
        foreach ($item in $project.items.nodes) {
            if (!$item.isArchived -and $item.content.id) { $values[$item.content.id] = [string]$item.fieldValueByName.name }
        }
        $next = $project.items.pageInfo
        if ($next.hasNextPage) {
            if (!$next.endCursor -or $seen.ContainsKey($next.endCursor)) { throw 'Project cursor did not advance' }
            $seen[$next.endCursor]=$true
            $vars.after=$next.endCursor
        }
    } while ($next.hasNextPage)
    return $values
}

function Get-Dependencies {
    param([string]$IssueID, [ValidateSet('blockedBy','blocking')][string]$Relation)
    $query = @'
query($id:ID!, $after:String) {
  node(id:$id) {
    ... on Issue {
      id
      RELATION(first:100,after:$after) {
        pageInfo { hasNextPage endCursor }
        nodes { id state repository { nameWithOwner } }
      }
    }
  }
}
'@
    $query=$query.Replace('RELATION',$Relation)
    $vars=@{id=$IssueID;after=$null}
    $seen=@{}
    do {
        $node=(Invoke-Graph $query $vars).node
        if ($node.id -cne $IssueID -or !$node[$Relation].pageInfo) { throw 'Issue dependency could not be read' }
        foreach ($issue in $node[$Relation].nodes) { Write-Output -NoEnumerate $issue }
        $next=$node[$Relation].pageInfo
        if ($next.hasNextPage) {
            if (!$next.endCursor -or $seen.ContainsKey($next.endCursor)) { throw 'Dependency cursor did not advance' }
            $seen[$next.endCursor]=$true
            $vars.after=$next.endCursor
        }
    } while ($next.hasNextPage)
}

function Test-Prerequisites {
    param([string]$Id, [hashtable]$Statuses, [string]$Done)
    $all=@(Get-Dependencies $Id 'blockedBy')
    if (!$all.Count) { return $false }
    foreach ($before in $all) {
        if (!$before.id -or $before.repository.nameWithOwner -ine $repository -or $Statuses[$before.id] -cne $Done) {
            return $false
        }
    }
    return $true
}

function Invoke-PrerequisiteWorkflow {
    $project=$settings.project
    if (!$project.owner -or !$project.number -or !$project.field -or !$project.done -or !$project.waiting) {
        throw 'Configure the prerequisite Project and Status names'
    }
    $statuses=Get-ProjectStatuses $project
    $sourceID=[string]$execution.target.node_id
    if ($statuses[$sourceID] -ceq $project.done) {
        $ready=@(
            foreach ($candidate in @(Get-Dependencies $sourceID 'blocking')) {
                if ($candidate.id -and $candidate.repository.nameWithOwner -ieq $repository -and
                    $candidate.state -eq 'OPEN' -and $statuses[$candidate.id] -ceq $project.waiting -and
                    (Test-Prerequisites $candidate.id $statuses $project.done)) { $candidate.id }
            }
        )
        if ($ready.Count) { return New-Outcome 'completed' 'dependent_prerequisites_satisfied' 'Dependent Issues are ready' $ready }
        return New-Outcome 'noop' 'no_ready_dependents' 'No dependent Issue is ready'
    }
    if (Test-Prerequisites $sourceID $statuses $project.done) {
        return New-Outcome 'completed' 'prerequisites_satisfied' 'All recorded prerequisites are complete'
    }
    return New-Outcome 'waiting' 'prerequisites_pending' 'One or more prerequisites are incomplete or unavailable'
}
